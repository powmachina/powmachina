package explorer

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParsePool(t *testing.T) {
	a, p, err := ParsePool("powm1qtest, Suprnova, https://powm.suprnova.cc")
	if err != nil || a != "powm1qtest" || p.Name != "Suprnova" || p.URL != "https://powm.suprnova.cc" {
		t.Fatalf("%q %+v %v", a, p, err)
	}
	for _, bad := range []string{"", "powm1qtest", "powm1qtest,Name", "powm1qtest,,https://x.org",
		"powm1qtest,Name,http://x.org", "powm1qtest,Name,javascript:alert(1)", "powm1qtest,Name,https://",
		"nonsense,Name,https://x.org", "powm1\"x,Name,https://x.org", "powm1qtest,A name that is too long,https://x.org"} {
		if _, _, err := ParsePool(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

// A configured pool has its name next to its address everywhere a miner is listed; nobody else has one.
func TestPoolLabels(t *testing.T) {
	const a = "rpowm1qtest"
	tally := map[string]any{"shares": 3, "units": 2000, "miner_count": 2, "takes_shares": true, "miners": []any{
		map[string]any{"address": a, "shares": 2, "units": 1500},
		map[string]any{"address": "rpowm1qother", "shares": 1, "units": 500},
	}}
	node := fakeNode(t, map[string]any{"getsharepool": tally,
		"getrichlist": map[string]any{"supply_cogs": 100, "height": 25, "addresses": []any{
			map[string]any{"rank": 1, "address": a, "balance_cogs": 100, "share_permille": 1000}}}})
	defer node.Close()
	srv, err := NewServer(NewClient(node.URL, "", 5*time.Second), Config{BasePath: "/explorer",
		Pools: map[string]Pool{a: {Name: "Suprnova", URL: "https://powm.suprnova.cc"}}})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	for _, page := range []string{"/explorer/shares", "/explorer/richlist", "/explorer/rigs"} {
		if b := get(t, h, page).Body.String(); !strings.Contains(b, "· Suprnova</span>") {
			t.Errorf("%s: the pool's name is missing", page)
		}
	}
	if n := strings.Count(get(t, h, "/explorer/shares").Body.String(), "· Suprnova</span>"); n != 1 {
		t.Errorf("the shares page: %d labels, want 1", n)
	}
	if b := get(t, h, "/explorer/address/"+a).Body.String(); !strings.Contains(b, `<a href="https://powm.suprnova.cc" rel="noopener nofollow">Suprnova</a>`) {
		t.Error("the address page has no link to the pool")
	}
	var live Live
	if err := json.Unmarshal(get(t, h, "/explorer/api/sharepool").Body.Bytes(), &live); err != nil {
		t.Fatal(err)
	}
	for _, m := range live.Top {
		if want := map[bool]string{true: "Suprnova"}[m.Address == a]; m.Pool != want {
			t.Errorf("%s: pool %q, want %q", m.Address, m.Pool, want)
		}
	}
}
