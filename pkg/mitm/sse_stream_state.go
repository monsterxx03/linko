package mitm

import (
	"bufio"
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
)

var errNeedMoreData = errors.New("need more compressed data")

type feedReader struct {
	buf []byte
}

func (f *feedReader) Read(p []byte) (int, error) {
	if len(f.buf) == 0 {
		return 0, errNeedMoreData
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

type sseChunkState int

const (
	sseChunkSize sseChunkState = iota
	sseChunkData
	sseChunkCRLF
	sseChunkTrailers
	sseChunkDone
)

// sseChunkDecoder incrementally strips HTTP/1.1 Transfer-Encoding: chunked
// framing from SSE responses so we do not re-parse the whole response on every chunk.
type sseChunkDecoder struct {
	state          sseChunkState
	lineBuf        []byte
	chunkRemaining int64
	crlfRemaining  int
}

func (d *sseChunkDecoder) feed(in []byte) []byte {
	var out []byte
	i := 0
	for i < len(in) {
		switch d.state {
		case sseChunkDone:
			return out

		case sseChunkSize:
			nl := bytes.IndexByte(in[i:], '\n')
			if nl < 0 {
				d.lineBuf = append(d.lineBuf, in[i:]...)
				return out
			}
			d.lineBuf = append(d.lineBuf, in[i:i+nl+1]...)
			i += nl + 1

			line := strings.TrimRight(string(d.lineBuf), "\r\n")
			d.lineBuf = nil
			if semi := strings.IndexByte(line, ';'); semi >= 0 {
				line = line[:semi]
			}
			size, err := strconv.ParseInt(strings.TrimSpace(line), 16, 64)
			if err != nil || size < 0 {
				d.state = sseChunkDone
				return out
			}
			if size == 0 {
				d.state = sseChunkTrailers
			} else {
				d.chunkRemaining = size
				d.state = sseChunkData
			}

		case sseChunkData:
			avail := int64(len(in) - i)
			take := int(min(avail, d.chunkRemaining))
			out = append(out, in[i:i+take]...)
			i += take
			d.chunkRemaining -= int64(take)
			if d.chunkRemaining == 0 {
				d.crlfRemaining = 2
				d.state = sseChunkCRLF
			}

		case sseChunkCRLF:
			take := min(len(in)-i, d.crlfRemaining)
			i += take
			d.crlfRemaining -= take
			if d.crlfRemaining == 0 {
				d.state = sseChunkSize
			}

		case sseChunkTrailers:
			nl := bytes.IndexByte(in[i:], '\n')
			if nl < 0 {
				d.lineBuf = append(d.lineBuf, in[i:]...)
				return out
			}
			d.lineBuf = append(d.lineBuf, in[i:i+nl+1]...)
			i += nl + 1
			line := strings.TrimRight(string(d.lineBuf), "\r\n")
			d.lineBuf = nil
			if line == "" {
				d.state = sseChunkDone
				return out
			}
		}
	}
	return out
}

// pendingSSEState holds parsed metadata and incremental unframing/decoding state
// for a single streaming SSE response.
type pendingSSEState struct {
	hostname        string
	path            string
	headers         map[string]string
	contentType     string
	contentEncoding string
	statusCode      int
	isChunked       bool
	chunkDec        *sseChunkDecoder

	rawMu   sync.Mutex
	rawBody []byte

	mu                sync.Mutex
	brFeed            *feedReader
	brReader          *brotli.Reader
	brFed             int
	brOut             []byte
	brBroken          bool
	lastDecodedRawLen int
	lastDecoded       []byte
	lastDecodedOK     bool
}

func newPendingSSEState(headerData []byte, initialBody []byte) *pendingSSEState {
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(headerData)), nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	hostname, path := "", ""
	if resp.Request != nil && resp.Request.URL != nil {
		hostname = resp.Request.Host
		path = resp.Request.URL.Path
	}

	isChunked := slices.Contains(resp.TransferEncoding, "chunked") ||
		strings.Contains(strings.ToLower(resp.Header.Get("Transfer-Encoding")), "chunked")
	st := &pendingSSEState{
		hostname:        hostname,
		path:            path,
		headers:         extractHeaders(resp.Header),
		contentType:     resp.Header.Get("Content-Type"),
		contentEncoding: getContentEncoding(resp.Header),
		statusCode:      resp.StatusCode,
		isChunked:       isChunked,
	}
	if isChunked {
		st.chunkDec = &sseChunkDecoder{state: sseChunkSize}
	}
	st.appendRawInput(initialBody)
	return st
}

func (st *pendingSSEState) appendRawInput(in []byte) {
	if len(in) == 0 {
		return
	}
	st.rawMu.Lock()
	defer st.rawMu.Unlock()

	if st.isChunked && st.chunkDec != nil {
		if decoded := st.chunkDec.feed(in); len(decoded) > 0 {
			st.rawBody = append(st.rawBody, decoded...)
		}
		return
	}
	st.rawBody = append(st.rawBody, in...)
}

func (st *pendingSSEState) snapshotMsg(logger *slog.Logger) *HTTPMessage {
	st.rawMu.Lock()
	n := len(st.rawBody)
	// Full slice expression freezes capacity so future appends to st.rawBody
	// never overwrite the slice handed to this snapshot.
	raw := st.rawBody[:n:n]
	st.rawMu.Unlock()

	return &HTTPMessage{
		Hostname:        st.hostname,
		Path:            st.path,
		Headers:         st.headers,
		ContentType:     st.contentType,
		IsResponse:      true,
		StatusCode:      st.statusCode,
		IsSSE:           true,
		RawBody:         raw,
		ContentEncoding: st.contentEncoding,
		decodeLogger:    logger,
		sseState:        st,
	}
}

func (st *pendingSSEState) decodeUpTo(rawBody []byte, contentEncoding, contentType string, logger *slog.Logger) ([]byte, bool) {
	if contentEncoding == "" {
		return rawBody, true
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	if enc == "br" {
		return st.decodeBrotliLocked(rawBody, logger)
	}

	if st.lastDecodedRawLen == len(rawBody) && st.lastDecoded != nil {
		return st.lastDecoded, st.lastDecodedOK
	}

	out, ok := decompressBodyWithStatus(rawBody, contentEncoding, contentType, logger)
	st.lastDecodedRawLen = len(rawBody)
	st.lastDecoded = out
	st.lastDecodedOK = ok
	return out, ok
}

func (st *pendingSSEState) decodeBrotliLocked(rawBody []byte, logger *slog.Logger) ([]byte, bool) {
	if !st.brBroken && len(rawBody) > st.brFed {
		if st.brReader == nil {
			st.brFeed = &feedReader{}
			st.brReader = brotli.NewReader(st.brFeed)
		}
		st.brFeed.buf = rawBody[st.brFed:]
		var tmp [16 * 1024]byte
		for {
			n, err := st.brReader.Read(tmp[:])
			if n > 0 {
				st.brOut = append(st.brOut, tmp[:n]...)
			}
			if err != nil {
				if !errors.Is(err, errNeedMoreData) {
					st.brBroken = true
					if logger != nil && len(st.brOut) == 0 {
						logger.Warn("Failed to decompress brotli SSE stream", "error", err)
					}
				}
				break
			}
			if n == 0 {
				break
			}
		}
		consumed := len(rawBody) - st.brFed - len(st.brFeed.buf)
		st.brFed += consumed
	}

	if len(st.brOut) > 0 {
		return bytes.Clone(st.brOut), true
	}
	return rawBody, false
}
