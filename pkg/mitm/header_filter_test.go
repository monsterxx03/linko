package mitm

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

type chunkedTestReader struct {
	data      []byte
	chunkSize int
	pos       int
}

func (c *chunkedTestReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	end := min(c.pos+c.chunkSize, len(c.data))
	n := copy(p, c.data[c.pos:end])
	c.pos += n
	return n, nil
}

func TestRequestEncodingFilter(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		chunkSize int
		want      string
	}{
		{
			name:      "strip br and zstd keep gzip deflate",
			input:     "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nAccept-Encoding: gzip, deflate, br, zstd\r\nContent-Length: 2\r\n\r\n{}",
			chunkSize: 4096,
			want:      "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nAccept-Encoding: gzip, deflate\r\nContent-Length: 2\r\n\r\n{}",
		},
		{
			name:      "br only becomes identity",
			input:     "GET /stream HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: br\r\n\r\n",
			chunkSize: 4096,
			want:      "GET /stream HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: identity\r\n\r\n",
		},
		{
			name:      "quality params and lowercase header",
			input:     "POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\naccept-encoding: br;q=1.0, gzip;q=0.8, zstd;q=0.5\r\nContent-Length: 0\r\n\r\n",
			chunkSize: 3, // split across tiny reads
			want:      "POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\naccept-encoding: gzip;q=0.8\r\nContent-Length: 0\r\n\r\n",
		},
		{
			name:      "body containing Accept-Encoding br is untouched",
			input:     "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nAccept-Encoding: gzip, br\r\nContent-Length: 27\r\n\r\n\r\nAccept-Encoding: br\r\nbody",
			chunkSize: 7,
			want:      "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nAccept-Encoding: gzip\r\nContent-Length: 27\r\n\r\n\r\nAccept-Encoding: br\r\nbody",
		},
		{
			name: "keep-alive multiple requests fixed and chunked",
			input: "POST /1 HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: br, gzip\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n" +
				"GET /2 HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: br\r\n\r\n",
			chunkSize: 5,
			want: "POST /1 HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n" +
				"GET /2 HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: identity\r\n\r\n",
		},
		{
			name:      "non-http binary passthrough",
			input:     "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\nAccept-Encoding: br\r\n",
			chunkSize: 4,
			want:      "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\nAccept-Encoding: br\r\n",
		},
		{
			name:      "websocket upgrade switches to passthrough",
			input:     "GET /ws HTTP/1.1\r\nHost: ws.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nAccept-Encoding: gzip, br\r\n\r\nraw-ws-frame-Accept-Encoding: br",
			chunkSize: 11,
			want:      "GET /ws HTTP/1.1\r\nHost: ws.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nAccept-Encoding: gzip\r\n\r\nraw-ws-frame-Accept-Encoding: br",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRequestEncodingFilter(&chunkedTestReader{
				data:      []byte(tt.input),
				chunkSize: tt.chunkSize,
			})
			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("ReadAll failed: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("got:\n%q\nwant:\n%q", string(got), tt.want)
			}
		})
	}
}

func TestRequestEncodingFilter_LargeBodyZeroCopyPath(t *testing.T) {
	body := strings.Repeat("x", 100*1024)
	req := "POST /upload HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: gzip, br\r\nContent-Length: 102400\r\n\r\n" + body
	r := NewRequestEncodingFilter(bytes.NewBufferString(req))
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	want := "POST /upload HTTP/1.1\r\nHost: a.com\r\nAccept-Encoding: gzip\r\nContent-Length: 102400\r\n\r\n" + body
	if string(got) != want {
		t.Fatalf("large body mismatch: got len %d, want len %d", len(got), len(want))
	}
}
