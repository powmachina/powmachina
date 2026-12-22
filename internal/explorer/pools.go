package explorer

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

// Pool is a mining pool's name on its payout address. Only pools whose operator agreed to it are
// configured; the explorer never guesses who an address belongs to.
type Pool struct {
	Name string
	URL  string // the pool's site, https
}

// poolNameMax keeps a name inside the leaderboard's address column on a phone.
const poolNameMax = 14

// ParsePool reads one -pool value, "<address>,<name>,<https URL>".
func ParsePool(s string) (string, Pool, error) {
	f := strings.SplitN(s, ",", 3)
	if len(f) != 3 {
		return "", Pool{}, fmt.Errorf("pool %q: want <address>,<name>,<https URL>", s)
	}
	addr, name, link := strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2])
	if !strings.Contains(addr, "powm1") || strings.ContainsFunc(addr, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		return "", Pool{}, fmt.Errorf("pool %q: not an address", s)
	}
	if n := len([]rune(name)); n == 0 || n > poolNameMax || strings.ContainsFunc(name, unicode.IsControl) {
		return "", Pool{}, fmt.Errorf("pool %q: the name has to have 1 to %d characters", s, poolNameMax)
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", Pool{}, fmt.Errorf("pool %q: the link has to be an https URL", s)
	}
	return addr, Pool{Name: name, URL: link}, nil
}

// pool is the pool of an address, nil for everybody else.
func (s *Server) pool(addr string) *Pool {
	if p, ok := s.cfg.Pools[addr]; ok {
		return &p
	}
	return nil
}
