package dns

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/miekg/dns"
	"github.com/monsterxx03/linko/pkg/ipdb"
	"github.com/monsterxx03/linko/pkg/proxy"
)

// DNSSplitter handles DNS query splitting based on IP geolocation
type DNSSplitter struct {
	domestic         []string
	foreign          []string
	useTCPForForeign bool
	upstream         *proxy.UpstreamClient
	client           *dns.Client
	isChinaIP        func(string) bool
}

// NewDNSSplitter creates a new DNS splitter
func NewDNSSplitter(domesticDNS, foreignDNS []string, useTCPForForeign bool, upstream *proxy.UpstreamClient) *DNSSplitter {
	return &DNSSplitter{
		domestic:         domesticDNS,
		foreign:          foreignDNS,
		useTCPForForeign: useTCPForForeign,
		upstream:         upstream,
		client:           &dns.Client{Timeout: 5 * time.Second},
		isChinaIP:        ipdb.IsChinaIP,
	}
}

// SplitQuery splits a DNS query based on IP geolocation
func (s *DNSSplitter) SplitQuery(ctx context.Context, question *dns.Msg) (*dns.Msg, error) {
	if len(question.Question) == 0 {
		return nil, fmt.Errorf("empty DNS question")
	}

	qname := question.Question[0].Name

	// Query domestic DNS first
	domesticResp, domesticErr := s.queryDNS(ctx, question, s.domestic, false)
	if domesticErr == nil && domesticResp != nil {
		// NXDOMAIN is authoritative and globally consistent (the name does
		// not exist), so there is no point querying foreign DNS too.
		if domesticResp.Rcode == dns.RcodeNameError {
			slog.Debug("domestic DNS returned NXDOMAIN", "qname", qname)
			return domesticResp, nil
		}
		// Check if response IPs are domestic
		if s.areIPsDomestic(domesticResp) {
			slog.Debug("using domestic DNS result", "qname", qname, "dns", s.domestic)
			return domesticResp, nil
		}
		slog.Debug("domestic DNS returned foreign IPs, trying foreign DNS", "qname", qname)
	}

	// Query foreign DNS
	foreignResp, foreignErr := s.queryDNS(ctx, question, s.foreign, s.useTCPForForeign)
	if foreignErr != nil || foreignResp == nil {
		// If foreign query failed, return domestic response if available
		if domesticResp != nil {
			slog.Warn("foreign DNS failed, using domestic DNS result", "qname", qname, "error", foreignErr)
			return domesticResp, nil
		}
		return nil, fmt.Errorf("both domestic and foreign DNS queries failed: domestic=%v, foreign=%v", domesticErr, foreignErr)
	}

	slog.Debug("using foreign DNS result", "qname", qname, "dns", s.foreign)
	return foreignResp, nil
}

// queryDNS sends a DNS query to the specified servers
func (s *DNSSplitter) queryDNS(ctx context.Context, msg *dns.Msg, servers []string, useTCP bool) (*dns.Msg, error) {
	var lastErr error
	var response *dns.Msg

	for _, server := range servers {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		var resp *dns.Msg
		var err error

		host, port := serverHostPort(server)
		addr := net.JoinHostPort(host, strconv.Itoa(port))

		if useTCP && s.upstream != nil && s.upstream.IsEnabled() {
			var conn net.Conn
			conn, err = s.upstream.Connect(host, port)
			if err != nil {
				lastErr = err
				continue
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			client := &dns.Client{Net: "tcp", Timeout: 5 * time.Second}
			resp, _, err = client.ExchangeWithConn(msg, &dns.Conn{Conn: conn})
			_ = conn.Close()
		} else if useTCP {
			client := &dns.Client{Net: "tcp", Timeout: 5 * time.Second}
			resp, _, err = client.Exchange(msg, addr)
		} else {
			resp, _, err = s.client.Exchange(msg, addr)
		}

		if err != nil {
			lastErr = err
			continue
		}

		// Any authoritative answer (including NXDOMAIN/REFUSED) is a valid
		// response from this server; only transport-level errors above fall
		// through to the next server. Treating NXDOMAIN as failure here would
		// make the caller synthesize SERVFAIL for names that legitimately do
		// not exist, breaking negative caching on clients.
		if resp != nil {
			response = resp
			break
		}
	}

	if response == nil {
		return nil, lastErr
	}

	return response, nil
}

// serverHostPort splits a DNS server entry into host and port. Entries
// without an explicit port default to 53. Both plain IPs ("8.8.8.8") and
// host:port forms ("127.0.0.1:5353", "[::1]:5353") are accepted.
func serverHostPort(server string) (string, int) {
	host, portStr, err := net.SplitHostPort(server)
	if err != nil {
		return server, 53
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return server, 53
	}
	return host, port
}

// areIPsDomestic checks if all IPs in the response are domestic
func (s *DNSSplitter) areIPsDomestic(resp *dns.Msg) bool {
	checkChina := s.isChinaIP
	if checkChina == nil {
		checkChina = ipdb.IsChinaIP
	}
	for _, answer := range resp.Answer {
		switch a := answer.(type) {
		case *dns.A:
			ipStr := a.A.String()
			if checkChina(ipStr) {
				return true
			}
		}
	}

	return false
}
