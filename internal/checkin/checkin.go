package checkin

import (
	"context"
	"log"
	"time"

	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
)

type Runner struct {
	st   *store.Store
	pool *router.Pool
	stop chan struct{}
}

func New(st *store.Store, pool *router.Pool) *Runner {
	return &Runner{st: st, pool: pool, stop: make(chan struct{})}
}

// Start ticks every 30 minutes and signs in any account not done today.
func (r *Runner) Start() {
	go func() {
		r.Run(context.Background())
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				r.Run(context.Background())
			case <-r.stop:
				return
			}
		}
	}()
}

func (r *Runner) Stop() { close(r.stop) }

// Result is one check-in outcome row, reported by RunFiltered.
type Result struct {
	Provider, Account, Status, Detail string
}

func (r *Runner) Run(ctx context.Context) {
	_ = r.RunFiltered(ctx, "", false)
}

// RunFiltered signs in matching accounts. only="" means every provider;
// force=true retries even accounts already done today (the daily dedupe).
func (r *Runner) RunFiltered(ctx context.Context, only string, force bool) []Result {
	var out []Result
	for _, t := range r.pool.Targets() {
		if only != "" && t.Provider.ID() != only {
			continue
		}
		prov, ok := t.Provider.(provider.CheckIner)
		if !ok {
			out = append(out, Result{t.Provider.ID(), t.Account.Name, "skip", "provider has no check-in"})
			continue
		}
		if done, err := r.st.HasCheckinToday(t.Provider.ID(), t.Account.Name); err == nil && done && !force {
			out = append(out, Result{t.Provider.ID(), t.Account.Name, "skip", "already checked in today"})
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		detail, err := prov.CheckIn(cctx, t.Account)
		cancel()
		if err != nil {
			// captcha-gated check-ins are surfaced, never bypassed
			log.Printf("checkin %s/%s failed: %v", t.Provider.ID(), t.Account.Name, err)
			r.st.LogCheckin(t.Provider.ID(), t.Account.Name, "error", err.Error())
			out = append(out, Result{t.Provider.ID(), t.Account.Name, "error", err.Error()})
			continue
		}
		if detail == "" {
			continue // provider has no check-in endpoint configured
		}
		log.Printf("checkin %s/%s ok: %s", t.Provider.ID(), t.Account.Name, detail)
		r.st.LogCheckin(t.Provider.ID(), t.Account.Name, "ok", detail)
		out = append(out, Result{t.Provider.ID(), t.Account.Name, "ok", detail})
	}
	return out
}
