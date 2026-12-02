package mitm

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/rand"
	"testing"
)

// Benchmarks for the SSE parsing path. A streamed response is rebuilt from the
// accumulated bytes on every chunk, so these benchmarks expose the super-linear
// cost that changes to the deferred-decompression path should keep down.
//
// buildChunkedSSE makes a raw chunked HTTP/1.1 SSE response of about size
// bytes, optionally gzip-compressed, chunked at chunkSize.
func buildChunkedSSE(t testing.TB, size int, enc string, chunkSize int) []byte {
	t.Helper()
	r := rand.New(rand.NewSource(7))
	var plain bytes.Buffer
	for plain.Len() < size {
		tok := make([]byte, 24)
		r.Read(tok)
		fmt.Fprintf(&plain, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"%s\"}}\n\n", hex.EncodeToString(tok))
	}
	body := plain.Bytes()
	if enc == "gzip" {
		var c bytes.Buffer
		w := gzip.NewWriter(&c)
		w.Write(body)
		w.Close()
		body = c.Bytes()
	}

	out := bytes.Buffer{}
	ce := ""
	if enc != "" {
		ce = "Content-Encoding: " + enc + "\r\n"
	}
	fmt.Fprintf(&out, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n%sTransfer-Encoding: chunked\r\n\r\n", ce)
	for off := 0; off < len(body); off += chunkSize {
		end := min(off+chunkSize, len(body))
		fmt.Fprintf(&out, "%x\r\n", end-off)
		out.Write(body[off:end])
		out.WriteString("\r\n")
	}
	out.WriteString("0\r\n\r\n")
	return out.Bytes()
}

func feedSSE(b *testing.B, enc string, size, readSize int) {
	data := buildChunkedSSE(b, size, enc, 4*1024)
	p := NewHTTPProcessor(slog.Default(), DefaultMaxBodySize)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.ClearPending("r")
		for off := 0; off < len(data); off += readSize {
			end := min(off+readSize, len(data))
			p.ProcessResponse(data[off:end], "r")
		}
	}
}

func BenchmarkSSE_Chunked_Plain_40MB(b *testing.B) { feedSSE(b, "", 40<<20, 32*1024) }
func BenchmarkSSE_Chunked_Gzip_40MB(b *testing.B)  { feedSSE(b, "gzip", 40<<20, 32*1024) }
func BenchmarkSSE_Chunked_Plain_2MB(b *testing.B)  { feedSSE(b, "", 2<<20, 32*1024) }
func BenchmarkSSE_Chunked_Gzip_2MB(b *testing.B)   { feedSSE(b, "gzip", 2<<20, 32*1024) }
