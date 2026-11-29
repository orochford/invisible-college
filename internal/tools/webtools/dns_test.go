package webtools

import (
	"net"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDNS answers from a fixed zone over UDP (and says "truncated" for big.example, answered in full over TCP).
func fakeDNS(t *testing.T) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	name := func(s string) dnsmessage.Name { return dnsmessage.MustNewName(s) }
	hdr := func(n string, ty dnsmessage.Type, ttl uint32) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: name(n), Type: ty, Class: dnsmessage.ClassINET, TTL: ttl}
	}
	answer := func(q dnsmessage.Question) (dnsmessage.RCode, []dnsmessage.Resource) {
		n := strings.ToLower(q.Name.String())
		switch {
		case n == "nx.example.":
			return dnsmessage.RCodeNameError, nil
		case n == "fail.example.":
			return dnsmessage.RCodeServerFailure, nil
		case n == "www.example.org.":
			rs := []dnsmessage.Resource{{Header: hdr("www.example.org.", dnsmessage.TypeCNAME, 300), Body: &dnsmessage.CNAMEResource{CNAME: name("example.org.")}}}
			if q.Type == dnsmessage.TypeA {
				rs = append(rs, dnsmessage.Resource{Header: hdr("example.org.", dnsmessage.TypeA, 60), Body: &dnsmessage.AResource{A: [4]byte{93, 184, 215, 14}}})
			}
			return dnsmessage.RCodeSuccess, rs
		case n == "example.org.":
			switch q.Type {
			case dnsmessage.TypeA:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 120), Body: &dnsmessage.AResource{A: [4]byte{93, 184, 215, 14}}},
					{Header: hdr(n, q.Type, 120), Body: &dnsmessage.AResource{A: [4]byte{10, 0, 0, 1}}}}
			case dnsmessage.TypeAAAA:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 120), Body: &dnsmessage.AAAAResource{AAAA: [16]byte{0x26, 0x06, 0x28, 0, 2, 0x20, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0x01}}}}
			case dnsmessage.TypeMX:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 300), Body: &dnsmessage.MXResource{Pref: 10, MX: name("mail.example.org.")}}}
			case dnsmessage.TypeNS:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 86400), Body: &dnsmessage.NSResource{NS: name("a.iana-servers.net.")}}}
			case dnsmessage.TypeTXT:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 30), Body: &dnsmessage.TXTResource{TXT: []string{"v=spf1 -all", "a\"b\\c caf\xc3\xa9"}}}}
			case dnsmessage.TypeSOA:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 3600), Body: &dnsmessage.SOAResource{NS: name("ns.icann.org."), MBox: name("noc.dns.icann.org."),
					Serial: 2024081401, Refresh: 7200, Retry: 3600, Expire: 1209600, MinTTL: 3600}}}
			case 257:
				return 0, []dnsmessage.Resource{{Header: hdr(n, 257, 300), Body: &dnsmessage.UnknownResource{Type: 257,
					Data: append([]byte{0, 5}, []byte("issueletsencrypt.org")...)}}}
			case dnsmessage.TypeSRV:
				return 0, []dnsmessage.Resource{{Header: hdr(n, q.Type, 300), Body: &dnsmessage.SRVResource{Priority: 1, Weight: 2, Port: 5060, Target: name("sip.example.org.")}}}
			}
			return 0, nil
		case n == "14.215.184.93.in-addr.arpa.":
			return 0, []dnsmessage.Resource{{Header: hdr(n, dnsmessage.TypePTR, 300), Body: &dnsmessage.PTRResource{PTR: name("example.org.")}}}
		}
		return dnsmessage.RCodeSuccess, nil
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if m.Unpack(buf[:n]) != nil || len(m.Questions) == 0 {
				continue
			}
			rc, rs := answer(m.Questions[0])
			resp := dnsmessage.Message{Header: dnsmessage.Header{ID: m.ID, Response: true, RCode: rc, RecursionAvailable: true, RecursionDesired: true},
				Questions: m.Questions[:1], Answers: rs}
			out, err := resp.Pack()
			if err != nil {
				t.Error(err)
				continue
			}
			pc.WriteTo(out, addr)
		}
	}()
	return pc.LocalAddr().String()
}

func TestDNSLookupParity(t *testing.T) {
	d := newDB(t)
	addr := fakeDNS(t)
	host, port, _ := net.SplitHostPort(addr)
	old := DNSServers
	DNSServers = []string{addr}
	defer func() { DNSServers = old }()
	calls := []tcall{
		{Name: "dns_lookup", Args: `{"name":"example.org"}`},
		{Name: "dns_lookup", Args: `{"name":"example.org","record_types":["caa","srv","mx"]}`},
		{Name: "dns_lookup", Args: `{"name":"www.example.org","record_types":["A","CNAME","MX"]}`},
		{Name: "dns_lookup", Args: `{"name":"nx.example"}`},
		{Name: "dns_lookup", Args: `{"name":"empty.example"}`},
		{Name: "dns_lookup", Args: `{"name":"93.184.215.14"}`},
		{Name: "dns_lookup", Args: `{"name":"example.org","record_types":["BOGUS"]}`},
		{Name: "dns_lookup", Args: `{"name":"fail.example","record_types":["A"]}`},
	}
	prelude := "import dns.asyncresolver\n_R = dns.asyncresolver.Resolver\n" +
		"class _T(_R):\n    def __init__(self, *a, **k):\n        super().__init__(configure=False)\n" +
		"        self.nameservers = ['" + host + "']\n        self.port = " + port + "\n" +
		"dns.asyncresolver.Resolver = _T\n"
	_, _ = strconv.Atoi(port)
	py := pyRun(t, d, calls, nil, "DIXIE_TEST_PRELUDE="+prelude)
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
	t.Logf("%s\n%s", gol[0].Output, gol[1].Output)
}
