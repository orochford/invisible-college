package webtools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"dixie/internal/agent"
)

// dns_lookup with dnspython's resolver behaviour: the system's nameservers (/etc/resolv.conf), 2 s per try and
// 8 s in all, TCP when a reply is truncated, CNAME chains followed, records printed as dnspython's to_text.

// DNSServers overrides the nameservers ("host:port"); nil = /etc/resolv.conf (or 1.1.1.1 without one).
var DNSServers []string

func init() { add("dns_lookup", dnsLookup) }

var errNXDomain = errors.New("NXDOMAIN")
var errNoAnswer = errors.New("NoAnswer")

// dnsErr is a dnspython exception class name (LifetimeTimeout, NoNameservers, UnknownRdatatype, ...).
type dnsErr string

func (e dnsErr) Error() string { return string(e) }

var dnsTypes = map[string]dnsmessage.Type{"A": dnsmessage.TypeA, "AAAA": dnsmessage.TypeAAAA, "CNAME": dnsmessage.TypeCNAME,
	"MX": dnsmessage.TypeMX, "NS": dnsmessage.TypeNS, "TXT": dnsmessage.TypeTXT, "SOA": dnsmessage.TypeSOA,
	"PTR": dnsmessage.TypePTR, "SRV": dnsmessage.TypeSRV, "CAA": 257}

func nameservers() []string {
	if DNSServers != nil {
		return DNSServers
	}
	var out []string
	if f, err := os.Open("/etc/resolv.conf"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 2 && fs[0] == "nameserver" {
				out = append(out, net.JoinHostPort(fs[1], "53"))
			}
		}
		f.Close()
	}
	if len(out) == 0 {
		out = []string{"1.1.1.1:53"}
	}
	return out
}

// reverseName is dns.reversename.from_address.
func reverseName(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa.", v4[3], v4[2], v4[1], v4[0])
	}
	var b strings.Builder
	for i := len(ip) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "%x.%x.", ip[i]&0xf, ip[i]>>4)
	}
	return b.String() + "ip6.arpa."
}

func dnsLookup(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	name := a.Str("name", "")
	type target struct{ q, t string }
	var targets []target
	if ip := net.ParseIP(name); ip != nil && !strings.Contains(name, "%") {
		targets = []target{{reverseName(ip), "PTR"}}
	} else {
		types := a.StrList("record_types")
		if len(types) == 0 {
			types = []string{"A", "AAAA", "CNAME", "MX", "NS", "TXT", "SOA"}
		}
		for _, t := range types {
			targets = append(targets, target{name, strings.ToUpper(t)})
		}
	}
	var out []string
	for _, tg := range targets {
		recs, ttl, err := dnsResolve(ctx, tg.q, tg.t, time.Now().Add(8*time.Second)) // resolver.lifetime, per query
		switch {
		case errors.Is(err, errNoAnswer):
			continue
		case errors.Is(err, errNXDomain):
			return "NXDOMAIN: " + name + " does not exist", nil
		case err != nil:
			var de dnsErr
			if !errors.As(err, &de) {
				return "", err
			}
			out = append(out, fmt.Sprintf("%-5s error: %s", tg.t, string(de)))
			continue
		}
		for _, r := range recs {
			out = append(out, fmt.Sprintf("%-5s %s  (ttl %d)", tg.t, r, ttl))
		}
	}
	if len(out) == 0 {
		return "No records.", nil
	}
	return strings.Join(out, "\n"), nil
}

func absName(n string) string {
	if !strings.HasSuffix(n, ".") {
		n += "."
	}
	return n
}

// dnsResolve asks the nameservers for one name and type; it returns the records as text and the rrset's TTL.
func dnsResolve(ctx context.Context, qname, qtype string, deadline time.Time) ([]string, uint32, error) {
	t, ok := dnsTypes[qtype]
	if !ok {
		return nil, 0, dnsErr("UnknownRdatatype")
	}
	n, err := dnsmessage.NewName(absName(qname))
	if err != nil {
		return nil, 0, dnsErr("NameTooLong")
	}
	id := uint16(rand.IntN(65536))
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	b.EnableCompression()
	b.StartQuestions()
	b.Question(dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET})
	b.StartAdditionals()
	var rh dnsmessage.ResourceHeader
	rh.SetEDNS0(1232, dnsmessage.RCodeSuccess, false)
	b.OPTResource(rh, dnsmessage.OPTResource{})
	query, err := b.Finish()
	if err != nil {
		return nil, 0, err
	}
	servers := nameservers()
	failed := 0
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		srv := servers[attempt%len(servers)]
		left := time.Until(deadline)
		reply, err := dnsExchange(ctx, srv, query, id, min(2*time.Second, left), false)
		if err == nil && reply.Header.Truncated {
			reply, err = dnsExchange(ctx, srv, query, id, min(2*time.Second, time.Until(deadline)), true)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			continue
		}
		switch reply.Header.RCode {
		case dnsmessage.RCodeNameError:
			return nil, 0, errNXDomain
		case dnsmessage.RCodeSuccess:
			return dnsAnswer(reply, absName(qname), t)
		default: // SERVFAIL, REFUSED, ...: try the others, then give up
			failed++
			if failed >= len(servers) {
				return nil, 0, dnsErr("NoNameservers")
			}
		}
	}
	return nil, 0, dnsErr("LifetimeTimeout")
}

func dnsExchange(ctx context.Context, srv string, query []byte, id uint16, timeout time.Duration, tcp bool) (*dnsmessage.Message, error) {
	netw := "udp"
	if tcp {
		netw = "tcp"
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, netw, srv)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	msg := query
	if tcp {
		msg = append([]byte{byte(len(query) >> 8), byte(len(query))}, query...)
	}
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	var raw []byte
	if tcp {
		if _, err := ioReadFull(conn, buf[:2]); err != nil {
			return nil, err
		}
		l := int(buf[0])<<8 | int(buf[1])
		if _, err := ioReadFull(conn, buf[:l]); err != nil {
			return nil, err
		}
		raw = buf[:l]
	} else {
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return nil, err
			}
			if n >= 2 && uint16(buf[0])<<8|uint16(buf[1]) == id {
				raw = buf[:n]
				break
			}
		}
	}
	var m dnsmessage.Message
	if err := m.Unpack(raw); err != nil {
		return nil, err
	}
	return &m, nil
}

func ioReadFull(c net.Conn, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		k, err := c.Read(b[n:])
		n += k
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// dnsAnswer is dns.resolver.Answer: follow CNAMEs from qname through the answer section to the rrset of type t.
func dnsAnswer(m *dnsmessage.Message, qname string, t dnsmessage.Type) ([]string, uint32, error) {
	name := strings.ToLower(qname)
	for hops := 0; hops < 16; hops++ {
		var recs []string
		seen := map[string]bool{}
		var ttl uint32
		var cname string
		for _, rr := range m.Answers {
			if strings.ToLower(rr.Header.Name.String()) != name {
				continue
			}
			if rr.Header.Type == t {
				txt := rdataText(rr)
				if !seen[txt] {
					seen[txt] = true
					recs = append(recs, txt)
				}
				if len(recs) == 1 || rr.Header.TTL < ttl {
					ttl = rr.Header.TTL
				}
			} else if rr.Header.Type == dnsmessage.TypeCNAME && t != dnsmessage.TypeCNAME {
				if c, ok := rr.Body.(*dnsmessage.CNAMEResource); ok {
					cname = strings.ToLower(c.CNAME.String())
				}
			}
		}
		if len(recs) > 0 {
			return recs, ttl, nil
		}
		if cname == "" {
			return nil, 0, errNoAnswer
		}
		name = cname
	}
	return nil, 0, errNoAnswer
}

// dnsQuote is dnspython's quoting of a character-string: "..." with \" \\ and \DDD for bytes outside 0x20-0x7e.
func dnsQuote(b []byte) string {
	var s strings.Builder
	s.WriteByte('"')
	for _, c := range b {
		switch {
		case c == '"' || c == '\\':
			s.WriteByte('\\')
			s.WriteByte(c)
		case c >= 0x20 && c < 0x7f:
			s.WriteByte(c)
		default:
			fmt.Fprintf(&s, "\\%03d", c)
		}
	}
	s.WriteByte('"')
	return s.String()
}

func rdataText(rr dnsmessage.Resource) string {
	switch b := rr.Body.(type) {
	case *dnsmessage.AResource:
		return net.IP(b.A[:]).String()
	case *dnsmessage.AAAAResource:
		return net.IP(b.AAAA[:]).String()
	case *dnsmessage.CNAMEResource:
		return b.CNAME.String()
	case *dnsmessage.NSResource:
		return b.NS.String()
	case *dnsmessage.PTRResource:
		return b.PTR.String()
	case *dnsmessage.MXResource:
		return strconv.Itoa(int(b.Pref)) + " " + b.MX.String()
	case *dnsmessage.SRVResource:
		return fmt.Sprintf("%d %d %d %s", b.Priority, b.Weight, b.Port, b.Target.String())
	case *dnsmessage.SOAResource:
		return fmt.Sprintf("%s %s %d %d %d %d %d", b.NS.String(), b.MBox.String(), b.Serial, b.Refresh, b.Retry, b.Expire, b.MinTTL)
	case *dnsmessage.TXTResource:
		parts := make([]string, len(b.TXT))
		for i, t := range b.TXT {
			parts[i] = dnsQuote([]byte(t))
		}
		return strings.Join(parts, " ")
	case *dnsmessage.UnknownResource:
		if rr.Header.Type == 257 && len(b.Data) >= 2 { // CAA: flags tag "value"
			l := int(b.Data[1])
			if 2+l <= len(b.Data) {
				return fmt.Sprintf("%d %s %s", b.Data[0], string(b.Data[2:2+l]), dnsQuote(b.Data[2+l:]))
			}
		}
		return fmt.Sprintf("\\# %d %x", len(b.Data), b.Data)
	}
	return rr.Body.GoString()
}
