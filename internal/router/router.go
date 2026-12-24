package router

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"sync"
	"time"

	"freetokens/internal/provider"
)

// Target is one (provider, account) pair eligible to serve traffic.
type Target struct {
	Provider provider.Provider
	Account  *provider.Account
}

// Pool holds all targets, tracks cooldowns after quota/auth errors,
// and pins conversations to one account for prompt-cache affinity.
type Pool struct {
	mu       sync.Mutex
	targets  []Target
	byModel  map[string][]int // exposed model -> target indexes
	groups   map[string][]int
	cooldown map[int]time.Time
	penalty  map[int]time.Duration
	affinity map[string]affinityEntry
	now      func() time.Time
}

type affinityEntry struct {
	index int
	until time.Time
}

const affinityTTL = 30 * time.Minute

func New() *Pool {
	return &Pool{
		byModel:  map[string][]int{},
		groups:   map[string][]int{},
		cooldown: map[int]time.Time{},
		penalty:  map[int]time.Duration{},
		affinity: map[string]affinityEntry{},
		now:      time.Now,
	}
}

// AddProvider registers a provider; models are the exposed aliases
// (provider.ModelMap keys when set, else reported by Models()).
func (p *Pool) AddProvider(prov provider.Provider, accounts []*provider.Account, exposedModels []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, acc := range accounts {
		idx := len(p.targets)
		p.targets = append(p.targets, Target{Provider: prov, Account: acc})
		for _, m := range exposedModels {
			p.byModel[m] = append(p.byModel[m], idx)
		}
	}
}

func (p *Pool) SetGroup(name string, providerIDs []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var idxs []int
	seen := map[int]bool{}
	for _, pid := range providerIDs {
		for i, t := range p.targets {
			if t.Provider.ID() == pid && !seen[i] {
				seen[i] = true
				idxs = append(idxs, i)
			}
		}
		if len(idxs) == 0 {
			return fmt.Errorf("group %q: no known provider %q", name, pid)
		}
	}
	p.groups[name] = idxs
	return nil
}

func (p *Pool) Models() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for m := range p.byModel {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// ModelInfo is one (model, provider) row for listings.
type ModelInfo struct {
	Model       string
	Provider    string
	DisplayName string
	Free        bool
}

// Pair is one routable (model, provider) row: which model name a client may ask
// for, and which upstream serves it.
type Pair struct {
	Model    string
	Provider string
}

// providerRef is a provider and the account DescribeStream calls it with. Only one
// account per provider is used for descriptions because a provider's label for a
// model is a property of the provider, not of the account.
type providerRef struct {
	prov provider.Provider
	acc  *provider.Account
}

// pairs lists every routable (model, provider) pair together with the providers that
// can describe it. The lock is held only while copying, never while a provider is
// asked anything: a description is a network call and must not block routing.
func (p *Pool) pairs() ([]Pair, []providerRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	var provs []providerRef
	var out []Pair
	for m, idxs := range p.byModel {
		for _, i := range idxs {
			t := p.targets[i]
			id := t.Provider.ID()
			out = append(out, Pair{Model: m, Provider: id})
			if !seen[id] {
				seen[id] = true
				provs = append(provs, providerRef{t.Provider, t.Account})
			}
		}
	}
	return out, provs
}

// DescribeStream lists the routable pairs and reports each provider's rows as soon as
// that provider answers, instead of joining them into one answer at the end.
//
// Every provider's description is a network call, and they used to be issued one after
// another: a single upstream that took ten seconds put the whole list ten seconds out,
// even though every other provider had answered at once. Here the provinces are asked
// concurrently and the callback runs per provider, so the caller can show what has
// arrived. Providers that cannot describe their models — or that fail — still
// contribute their pairs with an empty display name, which is what Describe always did
// for them; a failed call must not make models disappear from the list.
//
// The callback runs on the goroutine that issued that provider's call and may therefore
// run concurrently; the caller is responsible for serialising anything it shares.
func (p *Pool) DescribeStream(ctx context.Context, emit func(Pair, []provider.ModelDesc)) {
	pairs, provs := p.pairs()
	byProv := map[string][]Pair{}
	for _, pr := range pairs {
		byProv[pr.Provider] = append(byProv[pr.Provider], pr)
	}

	var wg sync.WaitGroup
	for _, pv := range provs {
		rows := byProv[pv.prov.ID()]
		d, ok := pv.prov.(provider.ModelDescriber)
		if !ok {
			for _, r := range rows {
				emit(r, nil)
			}
			continue
		}
		wg.Add(1)
		go func(d provider.ModelDescriber, rows []Pair, acc *provider.Account) {
			defer wg.Done()
			descs, err := d.ModelsDetailed(ctx, acc)
			if err != nil {
				descs = nil
			}
			for _, r := range rows {
				emit(r, descs)
			}
		}(d, rows, pv.acc)
	}
	wg.Wait()
}

// Describe joins exposed models with provider-supplied display labels.
func (p *Pool) Describe(ctx context.Context) []ModelInfo {
	type key struct{ model, provider string }
	seen := map[key]bool{}
	var out []ModelInfo
	// Sorted afterwards: DescribeStream answers in whatever order the providers reply,
	// and callers of this one expect the stable order the pool has always given.
	p.DescribeStream(ctx, func(pair Pair, descs []provider.ModelDesc) {
		k := key{pair.Model, pair.Provider}
		if seen[k] {
			return
		}
		seen[k] = true
		mi := ModelInfo{Model: pair.Model, Provider: pair.Provider}
		for _, d := range descs {
			if d.Name == pair.Model {
				mi.DisplayName = d.DisplayName
				mi.Free = d.Free
				break
			}
		}
		out = append(out, mi)
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

// Targets snapshots all (provider, account) pairs for background workers.
func (p *Pool) Targets() []Target {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Target(nil), p.targets...)
}

// Pick returns candidate targets for a model in preference order:
// sticky account first, then declaration order, skipping cooldowns.
func (p *Pool) Pick(model, sessionSeed string) []Target {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := p.now()
	candidates := p.byModel[model]

	var order []int
	if sessionSeed != "" {
		key := hashSeed(sessionSeed)
		if e, ok := p.affinity[key]; ok && e.until.After(idle) {
			for _, i := range candidates {
				if i == e.index {
					order = append(order, i)
					break
				}
			}
		}
	}
	// declaration order routing (magpie group routing=order): the first
	// healthy target serves, exhausted ones get parked via Report()
	for _, i := range candidates {
		if !contains(order, i) {
			order = append(order, i)
		}
	}

	var out []Target
	for _, i := range order {
		if until, ok := p.cooldown[i]; ok && until.After(idle) {
			continue
		}
		out = append(out, p.targets[i])
	}
	if len(out) == 0 {
		// everything cooling down: fall back to earliest-recovery target
		best, bestUntil := -1, time.Now().Add(time.Hour*24*365)
		for _, i := range order {
			if u, ok := p.cooldown[i]; ok && u.Before(bestUntil) {
				best, bestUntil = i, u
			}
		}
		if best >= 0 {
			out = append(out, p.targets[best])
		}
	}
	return out
}

// Bind pins a session to the target that just succeeded.
func (p *Pool) Bind(sessionSeed string, t Target) {
	if sessionSeed == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.targets {
		if p.targets[i].Provider == t.Provider && p.targets[i].Account == t.Account {
			p.affinity[hashSeed(sessionSeed)] = affinityEntry{index: i, until: p.now().Add(affinityTTL)}
			return
		}
	}
}

// Report feeds the outcome back so quota/auth errors park the account.
func (p *Pool) Report(t Target, err error) {
	if err == nil {
		return
	}
	penalty := 0 * time.Minute
	switch {
	case provider.IsQuota(err):
		penalty = 6 * time.Hour
		// 上游在错误里自带重置时间时（如 workbuddy 429 code 6004 的
		// resetAt「将在 …重置」），冷却只封到窗口解除为止，而不是把
		// 一个小时级的频率窗口放大成固定 6 小时。
		if reset := provider.QuotaResetAt(err); !reset.IsZero() {
			until := time.Until(reset)
			if until < time.Minute {
				until = time.Minute // 别让马上到点的窗口产生 0 秒冷却（反复打上游）
			}
			if until < penalty {
				penalty = until
			}
		}
	case provider.IsAuth(err):
		penalty = 72 * time.Hour
	case provider.IsSuspended(err):
		// 账号被上游停用（SCNet 431）：重登也没用，冷却但不按凭据失效处理。
		penalty = 24 * time.Hour
	default:
		penalty = 3 * time.Minute // transient upstream failure
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.targets {
		if p.targets[i].Provider == t.Provider && p.targets[i].Account == t.Account {
			if u, ok := p.cooldown[i]; !ok || u.Before(p.now()) || p.penalty[i] < penalty {
				p.cooldown[i] = p.now().Add(penalty)
				p.penalty[i] = penalty
			}
			return
		}
	}
}

// Status returns a snapshot for the admin endpoint.
func (p *Pool) Status() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var out []map[string]any
	for i, t := range p.targets {
		m := map[string]any{"provider": t.Provider.ID(), "account": t.Account.Name}
		if u, ok := p.cooldown[i]; ok && u.After(now) {
			m["cooldown_until"] = u.Format(time.RFC3339)
		}
		out = append(out, m)
	}
	return out
}

func hashSeed(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h[:16])
}

func contains(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
