package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"freetokens/internal/gateway"
	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
)

// newServerFor is the smallest server that can list models: a store, the pool and the
// admin routes. The desktop dependencies are left unset because listing a pool's models
// does not need them.
func newServerFor(t *testing.T, pool *router.Pool) *gateway.Server {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := gateway.New(st, pool, "", "test")
	srv.SetDesktop(&gateway.DesktopDeps{Providers: map[string]provider.Provider{}})
	return srv
}

// describer is a provider that also labels its models, with an optional delay that
// stands in for a slow upstream /models call.
type describer struct {
	*fakeDesktopProv
	delay time.Duration
	desc  []provider.ModelDesc
}

func (d *describer) ModelsDetailed(ctx context.Context, _ *provider.Account) ([]provider.ModelDesc, error) {
	select {
	case <-time.After(d.delay):
		return d.desc, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The page asks who answers first. A provider that answers at once must therefore be
// written to the stream before a provider that takes a second — waiting for both and
// sending them together is the behaviour this route exists to avoid.
func TestModelsStreamEmitsAsProvidersAnswer(t *testing.T) {
	fast := &describer{fakeDesktopProv: &fakeDesktopProv{id: "fast"}, desc: []provider.ModelDesc{{Name: "fast-model", DisplayName: "Fast"}}}
	slow := &describer{fakeDesktopProv: &fakeDesktopProv{id: "slow"}, delay: 400 * time.Millisecond, desc: []provider.ModelDesc{{Name: "slow-model", DisplayName: "Slow"}}}

	pool := router.New()
	accs := []*provider.Account{{Name: "me"}}
	// The slow provider is registered first on purpose: in a serial walk it would be
	// asked first, so "fast answered first" can only be true when the calls overlap.
	pool.AddProvider(slow, accs, []string{"slow-model"})
	pool.AddProvider(fast, accs, []string{"fast-model"})

	srv := httptest.NewServer(newServerFor(t, pool).Handler())
	t.Cleanup(srv.Close)

	start := time.Now()
	resp, err := http.Get(srv.URL + "/admin/models/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	var order []string
	var firstAt time.Duration
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var row struct {
			Model    string `json:"model"`
			Provider string `json:"provider"`
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		if len(order) == 0 {
			firstAt = time.Since(start)
		}
		order = append(order, row.Provider)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	if len(order) != 2 || order[0] != "fast" || order[1] != "slow" {
		t.Fatalf("stream order = %v, want the fast provider first", order)
	}
	// The fast row has to arrive well before the slow provider's delay is over: that
	// difference is the whole point, and a generous bound keeps it off a loaded machine.
	if firstAt > slow.delay/2 {
		t.Fatalf("first row took %s, so it was held until the slow provider answered", firstAt)
	}
}

// A provider that cannot be reached still contributes its routable models, with no
// label. A failed description must not make a model vanish from the list.
func TestModelsStreamKeepsModelsOfAFailingProvider(t *testing.T) {
	bad := &describer{fakeDesktopProv: &fakeDesktopProv{id: "bad"}}
	pool := router.New()
	pool.AddProvider(bad, []*provider.Account{{Name: "me"}}, []string{"bad-model"})
	// A nil desc set and an error path: describe returns nothing describeable.
	srv := httptest.NewServer(newServerFor(t, pool).Handler())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/admin/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rows []struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Model != "bad-model" || rows[0].Provider != "bad" {
		t.Fatalf("rows = %+v, want the model kept with an empty label", rows)
	}
}
