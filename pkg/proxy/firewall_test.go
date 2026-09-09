package proxy

import (
	"io"
	"log/slog"
	"reflect"
	"testing"
)

func TestFilterIPv4CIDRs(t *testing.T) {
	// Silence warnings emitted for intentionally-invalid test entries,
	// restoring the original logger afterwards so other tests are unaffected.
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(old)

	cases := []struct {
		name   string
		input  []string
		output []string
	}{
		{
			name:   "valid ipv4 cidr normalized",
			input:  []string{"10.20.1.0/24"},
			output: []string{"10.20.1.0/24"},
		},
		{
			name:   "host bits masked off",
			input:  []string{"10.20.1.99/24"},
			output: []string{"10.20.1.0/24"},
		},
		{
			name:   "multiple cidrs preserved",
			input:  []string{"10.20.1.0/24", "192.168.5.0/16"},
			output: []string{"10.20.1.0/24", "192.168.0.0/16"},
		},
		{
			name:   "trims surrounding whitespace",
			input:  []string{" 10.20.1.0/24 "},
			output: []string{"10.20.1.0/24"},
		},
		{
			name:   "skips empty entries",
			input:  []string{"", "   ", "10.20.1.0/24"},
			output: []string{"10.20.1.0/24"},
		},
		{
			name:   "drops ipv6 cidr",
			input:  []string{"fd00::/8", "10.0.0.0/8"},
			output: []string{"10.0.0.0/8"},
		},
		{
			name:   "drops invalid entries",
			input:  []string{"not-a-cidr", "10.20.1.0/33", "10.20.1.0/24"},
			output: []string{"10.20.1.0/24"},
		},
		{
			name:   "drops bare ip without prefix",
			input:  []string{"10.20.1.5", "10.20.2.0/24"},
			output: []string{"10.20.2.0/24"},
		},
		{
			name:   "all invalid yields empty",
			input:  []string{"bogus", "fe80::/64"},
			output: nil,
		},
		{
			name:   "nil input yields nil",
			input:  nil,
			output: nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := FilterIPv4CIDRs(c.input)
			if !reflect.DeepEqual(got, c.output) {
				t.Errorf("FilterIPv4CIDRs(%v) = %v, want %v", c.input, got, c.output)
			}
		})
	}
}
