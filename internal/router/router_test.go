package router

import (
	"context"
	"sync"
	"testing"
	"time"

	"freetokens/internal/provider"
	"freetokens/internal/types"
)

// fakeProv is a provider whose description can be held or delayed, so a test can say
// exactly who answers first.
type fakeProv struct {
	id    string
	delay time.Duration
	desc  []provider.ModelDesc
}

func (p *fakeProv) ID() string   { return p.id }
func (p *fakeProv) Kind() string { return "fake" }
func (p *fakeProv) Models(_ context.Context, _ *provider.Account) ([]string, error) {
	var out []string
	for _, d := range p.desc {
		out = append(out, d.Name)
	}
	return out, nil
}
func (p *fakeProv) ChatStream(context.Context, *provider.Account, *types.ChatRequest, func([]byte) error) error {
	return nil
}
func (p *fakeProv) ModelsDetailed(ctx context.Context, _ *provider.Account) ([]provider.ModelDesc, error) {
	select {
	case <-time.After(p.delay):
		return p.desc, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The listing is a set of network calls, so a provider that answers immediately must
// not wait behind one that takes a second. This is the behaviour DescribeStream exists
// for: Describe used to walk the providers in order and join at the end.
func TestDescribeStreamEmitsEachProviderAsItAnswers(t *testing.T) {
	slow := &fakeProv{id: "slow", delay: 300 * time.Millisecond, desc: []provider.ModelDesc{{Name: "s"}}}
	fast := &fakeProv{id: "fast", desc: []provider.ModelDesc{{Name: "f", DisplayName: "Fast"}}}

	p := New()
	acc := []*provider.Account{{Name: "a"}}
	// Slow first: in a serial walk it would be asked first and the fast answer would
	// only arrive after it.
	p.AddProvider(slow, acc, []string{"s"})
	p.AddProvider(fast, acc, []string{"f"})

	var mu sync.Mutex
	var order []string
	start := time.Now()
	var fastAt time.Duration
	p.DescribeStream(context.Background(), func(pair Pair, _ []provider.ModelDesc) {
		mu.Lock()
		defer mu.Unlock()
		if pair.Provider == "fast" && fastAt == 0 {
			fastAt = time.Since(start)
		}
		order = append(order, pair.Provider)
	})

	if len(order) != 2 || order[0] != "fast" {
		t.Fatalf("order = %v, want the fast provider first", order)
	}
	if fastAt > slow.delay/2 {
		t.Fatalf("the fast provider was reported after %s: the calls ran one after another", fastAt)
	}

	// Describe keeps the stable, sorted order its callers rely on.
	infos := p.Describe(context.Background())
	if len(infos) != 2 || infos[0].Model != "f" || infos[0].DisplayName != "Fast" {
		t.Fatalf("Describe = %+v", infos)
	}
	if infos[1].Model != "s" || infos[1].DisplayName != "" {
		t.Fatalf("a provider with no label should keep an empty one: %+v", infos[1])
	}
}
