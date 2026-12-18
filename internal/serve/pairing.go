package serve

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	defaultPairPINTTL   = 5 * time.Minute
	maxPairPINFailures  = 5
)

// PairingManager manages a single active short-lived 6-digit numeric PIN for pairing mobile
// browsers and iOS/Android standalone Home Screen PWAs without copying long bearer tokens.
// After maxPairPINFailures wrong attempts, the active PIN is immediately burned.
type PairingManager struct {
	mu        sync.Mutex
	pin       string
	expiresAt time.Time
	failures  int
	now       func() time.Time
}

func NewPairingManager() *PairingManager {
	return &PairingManager{now: time.Now}
}

// Issue mints a new 6-digit numeric PIN valid for ttl (default 5 minutes), replacing any prior PIN.
func (p *PairingManager) Issue(ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = defaultPairPINTTL
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", time.Time{}, err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	p.mu.Lock()
	defer p.mu.Unlock()
	exp := p.now().Add(ttl)
	p.pin = code
	p.expiresAt = exp
	p.failures = 0
	return code, exp, nil
}

// Consume validates a 6-digit PIN candidate (ignoring spaces/hyphens) and burns it on success or
// after maxPairPINFailures failed attempts.
func (p *PairingManager) Consume(candidate string) bool {
	if p == nil {
		return false
	}
	clean := strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(candidate))
	if len(clean) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if clean[i] < '0' || clean[i] > '9' {
			return false
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pin == "" || !p.expiresAt.After(p.now()) {
		p.pin = ""
		p.failures = 0
		return false
	}
	if subtle.ConstantTimeCompare([]byte(clean), []byte(p.pin)) == 1 {
		p.pin = ""
		p.failures = 0
		return true
	}
	p.failures++
	if p.failures >= maxPairPINFailures {
		p.pin = ""
		p.failures = 0
	}
	return false
}

// DetectRecommendedBaseURL inspects local network interfaces when listenAddr binds a wildcard or
// non-loopback address, preferring Tailscale IPv4 (100.64.0.0/10 CGNAT) over private LAN IPv4.
func DetectRecommendedBaseURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil || port == "" {
		return ""
	}
	host = strings.TrimSpace(host)
	if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		return "http://" + net.JoinHostPort(host, port)
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		if !strings.EqualFold(host, "localhost") {
			return "http://" + net.JoinHostPort(host, port)
		}
		return ""
	}

	_, tailscaleNet, _ := net.ParseCIDR("100.64.0.0/10")
	var tailscaleIP, lanIP string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			if tailscaleNet != nil && tailscaleNet.Contains(ip4) && tailscaleIP == "" {
				tailscaleIP = ip4.String()
			} else if ip4.IsPrivate() && lanIP == "" {
				lanIP = ip4.String()
			}
		}
	}
	if tailscaleIP != "" {
		return "http://" + net.JoinHostPort(tailscaleIP, port)
	}
	if lanIP != "" {
		return "http://" + net.JoinHostPort(lanIP, port)
	}
	return ""
}
