package mitm

import (
	"bytes"
	"io"
	"strconv"
	"strings"
)

const maxFilterHeaderSize = 256 * 1024

type filterState int

const (
	filterStateHeaders filterState = iota
	filterStateFixedBody
	filterStateChunkedSize
	filterStateChunkedData
	filterStateChunkedCRLF
	filterStateChunkedTrailers
	filterStatePassthrough
)

// requestEncodingFilter wraps a client-to-server stream and strips encodings
// that hurt streaming SSE inspection (br, zstd) from HTTP/1.x Accept-Encoding
// request headers. Non-HTTP/1.x, upgraded (WebSocket), and malformed streams
// fall back to byte-for-byte passthrough.
type requestEncodingFilter struct {
	r              io.Reader
	state          filterState
	inBuf          []byte
	outBuf         []byte
	bodyRemaining  int64
	chunkRemaining int64
	lineBuf        []byte
	eof            bool
	readErr        error
}

// NewRequestEncodingFilter returns an io.Reader that rewrites Accept-Encoding
// headers on HTTP/1.x requests to drop brotli (br) and zstd so upstream servers
// return streamable encodings (gzip/deflate/identity).
func NewRequestEncodingFilter(r io.Reader) io.Reader {
	return &requestEncodingFilter{
		r:     r,
		state: filterStateHeaders,
	}
}

func (f *requestEncodingFilter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for {
		if len(f.outBuf) > 0 {
			n := copy(p, f.outBuf)
			f.outBuf = f.outBuf[n:]
			if len(f.outBuf) == 0 {
				f.outBuf = nil
			}
			return n, nil
		}

		// Fast path for fixed-length bodies and passthrough once buffers are drained.
		if f.state == filterStatePassthrough && len(f.inBuf) == 0 {
			if f.eof {
				return 0, f.readErr
			}
			return f.r.Read(p)
		}
		if f.state == filterStateFixedBody && len(f.inBuf) == 0 && f.bodyRemaining > 0 {
			if f.eof {
				return 0, f.readErr
			}
			maxRead := len(p)
			if int64(maxRead) > f.bodyRemaining {
				maxRead = int(f.bodyRemaining)
			}
			n, err := f.r.Read(p[:maxRead])
			f.bodyRemaining -= int64(n)
			if f.bodyRemaining == 0 {
				f.state = filterStateHeaders
			}
			if n > 0 {
				return n, nil
			}
			return 0, err
		}

		if f.eof {
			if len(f.inBuf) > 0 {
				f.outBuf = append(f.outBuf, f.inBuf...)
				f.inBuf = nil
				continue
			}
			return 0, f.readErr
		}

		var tmp [DefaultBufferSize]byte
		n, err := f.r.Read(tmp[:])
		if n > 0 {
			f.inBuf = append(f.inBuf, tmp[:n]...)
			f.processInput()
		}
		if err != nil {
			f.eof = true
			f.readErr = err
			if len(f.inBuf) > 0 {
				// Flush any remaining incomplete bytes on EOF/error.
				f.outBuf = append(f.outBuf, f.inBuf...)
				f.inBuf = nil
			}
		}
	}
}

func (f *requestEncodingFilter) processInput() {
	for len(f.inBuf) > 0 {
		switch f.state {
		case filterStatePassthrough:
			f.outBuf = append(f.outBuf, f.inBuf...)
			f.inBuf = nil
			return

		case filterStateHeaders:
			if !couldBeHTTPPrefix(f.inBuf) || len(f.inBuf) > maxFilterHeaderSize {
				f.state = filterStatePassthrough
				continue
			}
			idx := bytes.Index(f.inBuf, []byte("\r\n\r\n"))
			if idx < 0 {
				return
			}
			headerBlock := f.inBuf[:idx+4]
			f.inBuf = f.inBuf[idx+4:]

			rewritten, nextState, contentLen, ok := rewriteRequestHeaders(headerBlock)
			if !ok {
				f.outBuf = append(f.outBuf, headerBlock...)
				f.state = filterStatePassthrough
				continue
			}
			f.outBuf = append(f.outBuf, rewritten...)
			f.state = nextState
			f.bodyRemaining = contentLen

		case filterStateFixedBody:
			if f.bodyRemaining <= 0 {
				f.state = filterStateHeaders
				continue
			}
			take := min(int64(len(f.inBuf)), f.bodyRemaining)
			f.outBuf = append(f.outBuf, f.inBuf[:take]...)
			f.inBuf = f.inBuf[take:]
			f.bodyRemaining -= take
			if f.bodyRemaining == 0 {
				f.state = filterStateHeaders
			}

		case filterStateChunkedSize:
			idx := bytes.Index(f.inBuf, []byte("\r\n"))
			if idx < 0 {
				if len(f.inBuf) > 1024 {
					f.state = filterStatePassthrough
				}
				return
			}
			line := f.inBuf[:idx]
			f.outBuf = append(f.outBuf, f.inBuf[:idx+2]...)
			f.inBuf = f.inBuf[idx+2:]

			sizeStr := string(line)
			if semi := strings.IndexByte(sizeStr, ';'); semi >= 0 {
				sizeStr = sizeStr[:semi]
			}
			size, err := strconv.ParseInt(strings.TrimSpace(sizeStr), 16, 64)
			if err != nil || size < 0 {
				f.state = filterStatePassthrough
				continue
			}
			if size == 0 {
				f.lineBuf = nil
				f.state = filterStateChunkedTrailers
			} else {
				f.chunkRemaining = size
				f.state = filterStateChunkedData
			}

		case filterStateChunkedData:
			take := min(int64(len(f.inBuf)), f.chunkRemaining)
			f.outBuf = append(f.outBuf, f.inBuf[:take]...)
			f.inBuf = f.inBuf[take:]
			f.chunkRemaining -= take
			if f.chunkRemaining == 0 {
				f.state = filterStateChunkedCRLF
			}

		case filterStateChunkedCRLF:
			if len(f.inBuf) < 2 {
				return
			}
			if f.inBuf[0] != '\r' || f.inBuf[1] != '\n' {
				f.state = filterStatePassthrough
				continue
			}
			f.outBuf = append(f.outBuf, '\r', '\n')
			f.inBuf = f.inBuf[2:]
			f.state = filterStateChunkedSize

		case filterStateChunkedTrailers:
			// Consume trailer lines until an empty "\r\n" terminates the chunked body.
			for len(f.inBuf) > 0 {
				b := f.inBuf[0]
				f.outBuf = append(f.outBuf, b)
				f.lineBuf = append(f.lineBuf, b)
				f.inBuf = f.inBuf[1:]
				if len(f.lineBuf) >= 2 && f.lineBuf[len(f.lineBuf)-2] == '\r' && f.lineBuf[len(f.lineBuf)-1] == '\n' {
					if len(f.lineBuf) == 2 {
						f.lineBuf = nil
						f.state = filterStateHeaders
						break
					}
					f.lineBuf = nil
				} else if len(f.lineBuf) > maxFilterHeaderSize {
					f.lineBuf = nil
					f.state = filterStatePassthrough
					break
				}
			}
		}
	}
}

var httpRequestMethods = [][]byte{
	[]byte("GET "),
	[]byte("POST "),
	[]byte("HEAD "),
	[]byte("PUT "),
	[]byte("DELETE "),
	[]byte("PATCH "),
	[]byte("OPTIONS "),
	[]byte("CONNECT "),
	[]byte("TRACE "),
}

func couldBeHTTPPrefix(data []byte) bool {
	for _, m := range httpRequestMethods {
		if len(data) <= len(m) {
			if bytes.HasPrefix(m, data) {
				return true
			}
		} else if bytes.HasPrefix(data, m) {
			return true
		}
	}
	return false
}

// rewriteRequestHeaders filters br/zstd from Accept-Encoding while preserving all
// other headers verbatim. Returns (rewritten, nextState, contentLength, ok).
func rewriteRequestHeaders(headerBlock []byte) ([]byte, filterState, int64, bool) {
	if len(headerBlock) < 4 {
		return nil, filterStatePassthrough, 0, false
	}
	raw := string(headerBlock[:len(headerBlock)-4])
	lines := strings.Split(raw, "\r\n")
	if len(lines) == 0 {
		return nil, filterStatePassthrough, 0, false
	}

	reqLine := lines[0]
	if !strings.HasSuffix(reqLine, " HTTP/1.1") && !strings.HasSuffix(reqLine, " HTTP/1.0") {
		return nil, filterStatePassthrough, 0, false
	}

	var contentLength int64
	var isChunked bool
	var hasUpgrade bool
	var connUpgrade bool
	modified := false

	for i := 1; i < len(lines); i++ {
		line := lines[i]
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		name := line[:colon]
		val := strings.TrimSpace(line[colon+1:])
		lowerName := strings.ToLower(strings.TrimSpace(name))

		switch lowerName {
		case "accept-encoding":
			filtered := filterAcceptEncoding(val)
			if filtered != val {
				lines[i] = name + ": " + filtered
				modified = true
			}
		case "content-length":
			if cl, err := strconv.ParseInt(val, 10, 64); err == nil && cl > 0 {
				contentLength = cl
			}
		case "transfer-encoding":
			if strings.Contains(strings.ToLower(val), "chunked") {
				isChunked = true
			}
		case "upgrade":
			if strings.EqualFold(val, "websocket") {
				hasUpgrade = true
			}
		case "connection":
			if strings.Contains(strings.ToLower(val), "upgrade") {
				connUpgrade = true
			}
		}
	}

	nextState := filterStateHeaders
	switch {
	case hasUpgrade && connUpgrade:
		nextState = filterStatePassthrough
	case isChunked:
		nextState = filterStateChunkedSize
	case contentLength > 0:
		nextState = filterStateFixedBody
	}

	if !modified {
		return headerBlock, nextState, contentLength, true
	}

	var out bytes.Buffer
	out.Grow(len(headerBlock))
	for _, l := range lines {
		out.WriteString(l)
		out.WriteString("\r\n")
	}
	out.WriteString("\r\n")
	return out.Bytes(), nextState, contentLength, true
}

func filterAcceptEncoding(val string) string {
	parts := strings.Split(val, ",")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		coding := trimmed
		if semi := strings.IndexByte(coding, ';'); semi >= 0 {
			coding = strings.TrimSpace(coding[:semi])
		}
		switch strings.ToLower(coding) {
		case "br", "zstd":
			continue
		default:
			kept = append(kept, trimmed)
		}
	}
	if len(kept) == 0 {
		return "identity"
	}
	return strings.Join(kept, ", ")
}
