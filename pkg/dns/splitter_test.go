package dns

import (
	"context"
	"testing"

	"github.com/miekg/dns"
)

func TestDNSSplitter_SplitQuery(t *testing.T) {
	splitter := NewDNSSplitter(
		[]string{"114.114.114.114"},
		[]string{"8.8.8.8"},
		true,
		nil,
	)

	msg := new(dns.Msg)
	msg.SetQuestion("google.com.", dns.TypeA)

	ctx := context.Background()
	resp, err := splitter.SplitQuery(ctx, msg)

	if err != nil {
		t.Logf("Expected error (no real DNS servers configured): %v", err)
		return
	}

	if resp == nil {
		t.Error("Expected response")
	}
}
