package netutil

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func TestFirstUsableIP(t *testing.T) {
	tests := []struct {
		name    string
		cidr    string
		want    string
		wantErr bool
	}{
		{
			name:    "When IPv4 CIDR is provided, it should return the first ip of the network range",
			cidr:    "192.168.1.0/24",
			want:    "192.168.1.1",
			wantErr: false,
		},
		{
			name:    "When IPv6 CIDR is provided, it should return the first ip of the network range",
			cidr:    "2000::/3",
			want:    "2000::1",
			wantErr: false,
		},
		{
			name:    "When a malformed IPv4 CIDR is provided, it should return empty string and err",
			cidr:    "192.168.1.35.53/24",
			want:    "",
			wantErr: true,
		},
		{
			name:    "When a malformed IPv6 CIDR is provided, it should return empty string and err",
			cidr:    "2001::44444444444444/17",
			want:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FirstUsableIP(tt.cidr)
			if (err != nil) != tt.wantErr {
				t.Errorf("FirstUsableIP() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("FirstUsableIP() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsIPv4CIDR(t *testing.T) {
	tests := []struct {
		input       string
		expected    bool
		expectError bool
	}{
		// Valid IPv4 CIDRs
		{"192.168.1.0/24", true, false},
		{"10.0.0.0/8", true, false},

		// Valid IPv6 CIDRs
		{"2001:db8::/32", false, false},
		{"fd00::/8", false, false},

		// Invalid inputs
		{"invalid", false, true},
		{"192.168.1.1/33", false, true},  // Invalid CIDR prefix
		{"", false, true},                // Empty input
		{"1234::5678::/64", false, true}, // Malformed IP

		// Edge cases
		{"0.0.0.0/0", true, false},
		{"255.255.255.255/32", true, false},
	}

	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			g := NewWithT(t)
			result, err := IsIPv4CIDR(test.input)
			if test.expectError {
				g.Expect(err).To(HaveOccurred(), "Expected an error for input '%s'", test.input)
			} else {
				g.Expect(err).ToNot(HaveOccurred(), "Did not expect an error for input '%s'", test.input)
			}

			g.Expect(result).To(Equal(test.expected), "Unexpected result for input '%s'", test.input)
		})
	}
}

func TestIsIPv4Address(t *testing.T) {
	tests := []struct {
		input       string
		expected    bool
		expectError bool
	}{
		// Valid IPv4 addresses
		{"192.168.1.1", true, false},
		{"10.0.0.1", true, false},

		// Valid IPv6 addresses
		{"2001:db8::1", false, false},
		{"fd00::1", false, false},

		// Invalid inputs
		{"invalid", false, true},
		{"192.168.1.256", false, true}, // Invalid IPv4 address
		{"", false, true},              // Empty input
		{"1234::5678::1", false, true}, // Malformed IP

		// Edge cases
		{"0.0.0.0", true, false},
		{"255.255.255.255", true, false},
	}

	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			g := NewWithT(t)
			result, err := IsIPv4Address(test.input)
			if test.expectError {
				g.Expect(err).To(HaveOccurred(), "Expected an error for input '%s'", test.input)
			} else {
				g.Expect(err).ToNot(HaveOccurred(), "Did not expect an error for input '%s'", test.input)
			}

			g.Expect(result).To(Equal(test.expected), "Unexpected result for input '%s'", test.input)
		})
	}
}

func TestHostFromURL(t *testing.T) {
	tests := []struct {
		input    string
		expected string
		wantErr  bool
	}{
		{"http://example.com", "example.com", false},
		{"https://example.com:443", "example.com", false},
		{"http://localhost:8080", "localhost", false},
		{"https://127.0.0.1:9000", "127.0.0.1", false},
		{"ftp://example.org:21", "example.org", false},
		{"http://[::1]:8080", "::1", false},                // IPv6 localhost
		{"http://[2001:db8::1]:443", "2001:db8::1", false}, // IPv6 example
		{"??", "", true},           // Invalid URL
		{"http://:8080", "", true}, // Missing hostname
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			g := NewWithT(t)
			result, err := HostFromURL(tt.input)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

// startTestUDPServer starts an in-process minimal RFC 1035 UDP DNS responder
// for unit tests. handler receives the queried qtype (1=A, 5=CNAME, 28=AAAA)
// and returns rcode (0=NOERROR, 3=NXDOMAIN), optional IPv4 address for A, or
// optional CNAME target.
func startTestUDPServer(t *testing.T, handler func(qtype uint16) (rcode byte, a net.IP, cname string)) string {
	t.Helper()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start test UDP DNS server: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			// Walk past the QNAME in the question section.
			idx := 12
			for idx < n && buf[idx] != 0 {
				idx += int(buf[idx]) + 1
			}
			idx++ // null terminator
			if idx+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[idx : idx+2])
			questionEnd := idx + 4

			rcode, ipv4, cname := handler(qtype)
			resp := make([]byte, 0, 256)
			// Header: copy ID, set QR=1, AA=1, RCODE=rcode.
			resp = append(resp, buf[0], buf[1], 0x84, rcode)
			// QDCOUNT=1, ANCOUNT=0/1, NSCOUNT=0, ARCOUNT=0
			ancount := uint16(0)
			if rcode == 0 && ((qtype == 1 && ipv4 != nil) || (qtype == 5 && cname != "")) {
				ancount = 1
			}
			resp = binary.BigEndian.AppendUint16(resp, 1)
			resp = binary.BigEndian.AppendUint16(resp, ancount)
			resp = binary.BigEndian.AppendUint16(resp, 0)
			resp = binary.BigEndian.AppendUint16(resp, 0)
			// Copy Question verbatim.
			resp = append(resp, buf[12:questionEnd]...)
			if ancount == 1 {
				// Pointer to QNAME at offset 12.
				resp = append(resp, 0xc0, 0x0c)
				if qtype == 1 && ipv4 != nil {
					resp = binary.BigEndian.AppendUint16(resp, 1) // TYPE A
					resp = binary.BigEndian.AppendUint16(resp, 1) // CLASS IN
					resp = binary.BigEndian.AppendUint32(resp, 60)
					resp = binary.BigEndian.AppendUint16(resp, 4)
					resp = append(resp, ipv4.To4()...)
				} else if qtype == 5 && cname != "" {
					var rdata []byte
					for _, label := range strings.Split(strings.TrimSuffix(cname, "."), ".") {
						rdata = append(rdata, byte(len(label)))
						rdata = append(rdata, label...)
					}
					rdata = append(rdata, 0)
					resp = binary.BigEndian.AppendUint16(resp, 5) // TYPE CNAME
					resp = binary.BigEndian.AppendUint16(resp, 1) // CLASS IN
					resp = binary.BigEndian.AppendUint32(resp, 60)
					resp = binary.BigEndian.AppendUint16(resp, uint16(len(rdata)))
					resp = append(resp, rdata...)
				}
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	return pc.LocalAddr().String()
}

func resolverForAddr(addr string) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp", addr)
		},
	}
}

func TestResolveDNSHostname(t *testing.T) {
	t.Run("When authoritative NS returns an A record, it should succeed without calling fallback", func(t *testing.T) {
		g := NewWithT(t)
		addr := startTestUDPServer(t, func(qtype uint16) (byte, net.IP, string) {
			if qtype == 1 {
				return 0, net.ParseIP("20.1.2.3"), ""
			}
			return 0, nil, ""
		})

		fallbackCalled := false
		err := resolveDNSHostname(t.Context(), "ignition.service.example.com", dnsLookupFuncs{
			lookupNS: func(_ context.Context, zone string) ([]*net.NS, error) {
				if zone == "service.example.com" {
					return []*net.NS{{Host: "ns1.example.com."}}, nil
				}
				return nil, errors.New("no ns")
			},
			dialAuthorNS: func(_ string) *net.Resolver { return resolverForAddr(addr) },
			fallbackLookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
				fallbackCalled = true
				return nil, errors.New("fallback should not be called")
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(fallbackCalled).To(BeFalse())
	})

	t.Run("When authoritative NS returns NXDOMAIN, it should return error without calling fallback", func(t *testing.T) {
		g := NewWithT(t)
		addr := startTestUDPServer(t, func(_ uint16) (byte, net.IP, string) {
			return 3, nil, "" // NXDOMAIN
		})

		fallbackCalled := false
		err := resolveDNSHostname(t.Context(), "ignition.service.example.com", dnsLookupFuncs{
			lookupNS: func(_ context.Context, zone string) ([]*net.NS, error) {
				if zone == "service.example.com" {
					return []*net.NS{{Host: "ns1.example.com."}}, nil
				}
				return nil, errors.New("no ns")
			},
			dialAuthorNS: func(_ string) *net.Resolver { return resolverForAddr(addr) },
			fallbackLookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
				fallbackCalled = true
				return []net.IPAddr{{IP: net.ParseIP("1.2.3.4")}}, nil
			},
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(fallbackCalled).To(BeFalse(), "fallback must not be queried on authoritative NXDOMAIN to avoid negative-cache poisoning")
	})

	t.Run("When authoritative NS returns a cross-zone CNAME, it should resolve the CNAME target via fallback", func(t *testing.T) {
		g := NewWithT(t)
		addr := startTestUDPServer(t, func(qtype uint16) (byte, net.IP, string) {
			if qtype == 5 {
				return 0, nil, "lb.cloudapp.azure.com."
			}
			return 0, nil, ""
		})

		var fallbackHost string
		err := resolveDNSHostname(t.Context(), "ignition.service.example.com", dnsLookupFuncs{
			lookupNS: func(_ context.Context, zone string) ([]*net.NS, error) {
				if zone == "service.example.com" {
					return []*net.NS{{Host: "ns1.example.com."}}, nil
				}
				return nil, errors.New("no ns")
			},
			dialAuthorNS: func(_ string) *net.Resolver { return resolverForAddr(addr) },
			fallbackLookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
				fallbackHost = host
				return []net.IPAddr{{IP: net.ParseIP("20.2.3.4")}}, nil
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(fallbackHost).To(Equal("lb.cloudapp.azure.com"))
	})

	t.Run("When no authoritative NS is reachable, it should fall back to default resolver", func(t *testing.T) {
		g := NewWithT(t)
		fallbackCalled := false
		err := resolveDNSHostname(t.Context(), "ignition.internal.local", dnsLookupFuncs{
			lookupNS: func(_ context.Context, _ string) ([]*net.NS, error) {
				return nil, errors.New("no NS records")
			},
			dialAuthorNS: func(_ string) *net.Resolver { return nil },
			fallbackLookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
				fallbackCalled = true
				g.Expect(host).To(Equal("ignition.internal.local"))
				return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(fallbackCalled).To(BeTrue())
	})

	t.Run("When hostname is empty, it should return an error", func(t *testing.T) {
		g := NewWithT(t)
		err := resolveDNSHostname(t.Context(), "   ", defaultDNSLookupFuncs())
		g.Expect(err).To(HaveOccurred())
	})
}
