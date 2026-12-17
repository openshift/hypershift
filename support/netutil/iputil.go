package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// IsIPv4CIDR checks if the input string is an IPv4 CIDR.
func IsIPv4CIDR(input string) (bool, error) {
	_, ipnet, err := net.ParseCIDR(input)
	if err != nil {
		return false, fmt.Errorf("error parsing input '%s': not a valid CIDR", input)
	}
	if ipnet.IP.To4() != nil {
		return true, nil
	}
	return false, nil
}

// IsIPv4Address checks if the input string is an IPv4 address.
func IsIPv4Address(input string) (bool, error) {
	ip := net.ParseIP(input)
	if ip == nil {
		return false, fmt.Errorf("error parsing input '%s': not a valid IP address", input)
	}
	if ip.To4() != nil {
		return true, nil
	}
	return false, nil
}

// FirstUsableIP returns the first usable IP in both, IPv4 and IPv6 stacks.
func FirstUsableIP(cidr string) (string, error) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", fmt.Errorf("error validating the incoming CIDR %s: %w", cidr, err)
	}
	ip := ipNet.IP
	ip[len(ipNet.IP)-1]++
	return ip.String(), nil
}

type dnsLookupFuncs struct {
	lookupNS       func(ctx context.Context, name string) ([]*net.NS, error)
	dialAuthorNS   func(nsHost string) *net.Resolver
	fallbackLookup func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func defaultDNSLookupFuncs() dnsLookupFuncs {
	return dnsLookupFuncs{
		lookupNS: net.DefaultResolver.LookupNS,
		dialAuthorNS: func(nsHost string) *net.Resolver {
			addr := net.JoinHostPort(strings.TrimSuffix(nsHost, "."), "53")
			return &net.Resolver{
				PreferGo: true,
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, addr)
				},
			}
		},
		fallbackLookup: net.DefaultResolver.LookupIPAddr,
	}
}

// ResolveDNSHostname receives a hostname string and tries to resolve it.
// To avoid poisoning or hitting local resolver (CoreDNS) negative caches while
// waiting for freshly created external DNS records to propagate, it first
// queries an authoritative nameserver for the parent zone directly. If no
// authoritative nameserver can be reached (for example in private, split-horizon,
// or egress-restricted environments), it falls back to net.DefaultResolver.
// Returns error if the host can't be resolved.
func ResolveDNSHostname(ctx context.Context, hostName string) error {
	return resolveDNSHostname(ctx, hostName, defaultDNSLookupFuncs())
}

func resolveDNSHostname(ctx context.Context, hostName string, fns dnsLookupFuncs) error {
	trimmed := strings.TrimSuffix(strings.TrimSpace(hostName), ".")
	if trimmed == "" {
		return fmt.Errorf("couldn't resolve empty hostname")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// Discover authoritative nameservers for the parent zone without querying
	// hostName itself through the local caching resolver.
	if nsHosts := findAuthoritativeNS(timeoutCtx, trimmed, fns.lookupNS); len(nsHosts) > 0 {
		const maxNSAttempts = 2
		for i, nsHost := range nsHosts {
			if i >= maxNSAttempts {
				break
			}
			authResolver := fns.dialAuthorNS(nsHost)
			ips, err := authResolver.LookupIPAddr(timeoutCtx, trimmed)
			if err == nil && len(ips) > 0 {
				return nil
			}
			var dnsErr *net.DNSError
			if err != nil && errors.As(err, &dnsErr) && dnsErr.IsNotFound {
				// Authoritative nameservers do not recurse, so a cross-zone CNAME
				// returns no A/AAAA records here. Check whether a CNAME exists and,
				// if so, resolve its target via the default resolver.
				if cname, cnameErr := authResolver.LookupCNAME(timeoutCtx, trimmed); cnameErr == nil {
					target := strings.TrimSuffix(cname, ".")
					if target != "" && !strings.EqualFold(target, trimmed) {
						targetIPs, targetErr := fns.fallbackLookup(timeoutCtx, target)
						if targetErr == nil && len(targetIPs) > 0 {
							return nil
						}
						if targetErr != nil {
							return targetErr
						}
						return fmt.Errorf("couldn't resolve CNAME target %s for %s", target, hostName)
					}
				}
				// Authoritative NXDOMAIN/NODATA: return immediately without
				// querying the local resolver so we don't poison negative caches.
				return err
			}
		}
	}

	ips, err := fns.fallbackLookup(timeoutCtx, trimmed)
	if err == nil && len(ips) == 0 {
		err = fmt.Errorf("couldn't resolve %s", hostName)
	}

	return err
}

func findAuthoritativeNS(ctx context.Context, hostName string, lookupNS func(context.Context, string) ([]*net.NS, error)) []string {
	labels := strings.Split(hostName, ".")
	// Walk parent domains down to a two-label zone (e.g. example.com).
	for i := 1; i <= len(labels)-2; i++ {
		zone := strings.Join(labels[i:], ".")
		records, err := lookupNS(ctx, zone)
		if err != nil || len(records) == 0 {
			continue
		}
		hosts := make([]string, 0, len(records))
		for _, r := range records {
			if h := strings.TrimSuffix(strings.TrimSpace(r.Host), "."); h != "" {
				hosts = append(hosts, h)
			}
		}
		if len(hosts) > 0 {
			return hosts
		}
	}
	return nil
}

var (
	hasPortRegex = regexp.MustCompile(`:\d{1,5}$`)
)

func HostFromURL(addr string) (string, error) {
	parsedURL, err := url.Parse(addr)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL(%s): %w", addr, err)
	}
	hostPort := parsedURL.Host
	if hostPort == "" {
		return "", fmt.Errorf("missing host/port name in URL(%s)", addr)
	}
	if !hasPortRegex.MatchString(hostPort) {
		return hostPort, nil
	}
	hostName, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return "", fmt.Errorf("failed to split host/port from (%s): %w", hostPort, err)
	}
	if hostName == "" {
		return "", fmt.Errorf("missing host name in URL(%s)", addr)
	}
	return hostName, nil

}
