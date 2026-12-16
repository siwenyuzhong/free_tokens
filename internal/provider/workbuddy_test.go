package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fake WorkBuddy core-api: state -> token(pending then ready) -> refresh -> checkin.
func newWBServer(t *testing.T) (string, *int) {
	t.Helper()
	polls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/plugin/auth/state", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"state":   "st-1",
			"authUrl": "https://example.test/login?state=st-1",
		}})
	})
	mux.HandleFunc("GET /v2/plugin/auth/token", func(w http.ResponseWriter, r *http.Request) {
		polls++
		if polls < 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": wbPendingCode, "msg": "login ing..."})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"accessToken": "at-1", "refreshToken": "rt-1", "expiresIn": 7200, "uid": "u-9",
		}})
	})
	mux.HandleFunc("POST /v2/plugin/auth/token/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Refresh-Token") != "rt-1" {
			http.Error(w, `{"code":401,"msg":"bad rt"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"accessToken": "at-2", "refreshToken": "rt-2", "expiresIn": 7200, "uid": "u-9",
		}})
	})
	mux.HandleFunc("POST /v2/billing/meter/daily-checkin", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-2" {
			http.Error(w, `{"code":401}`, http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 10001, "msg": "今天已签到，请明天再来"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, &polls
}

type memStore struct{ m map[string]string }

func (m *memStore) GetCred(k string) (string, bool) { v, ok := m.m[k]; return v, ok }
func (m *memStore) SetCred(k, v string) {
	if m.m == nil {
		m.m = map[string]string{}
	}
	m.m[k] = v
}

func TestWorkbuddyLoginRefreshCheckin(t *testing.T) {
	base, polls := newWBServer(t)
	st := &memStore{}
	p := NewWorkbuddy(WorkbuddyConfig{ID: "wb", Endpoint: base})
	p.SetCredStore(st)
	acc := &Account{Name: "me"}

	var gotURL string
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.Login(ctx, acc, func(u string) { gotURL = u }); err != nil {
		t.Fatalf("login: %v", err)
	}
	if !strings.Contains(gotURL, "state=st-1") || !strings.Contains(gotURL, "ww_device_nonce=") {
		t.Fatalf("auth url not decorated: %s", gotURL)
	}
	if *polls < 3 {
		t.Fatalf("expected pending polls before success, got %d", *polls)
	}

	// expire the session so cred() must refresh
	c := p.loadCred(acc)
	if c == nil || c.access != "at-1" || c.uid != "u-9" {
		t.Fatalf("cred not persisted: %+v", c)
	}
	c.expire = time.Now().Add(-time.Minute)
	p.saveCred(acc, c)
	p.mu.Lock()
	p.creds[acc] = c
	p.mu.Unlock()

	c2, err := p.cred(ctx, acc)
	if err != nil {
		t.Fatalf("cred after expiry: %v", err)
	}
	if c2.access != "at-2" {
		t.Fatalf("refresh did not replace token: %s", c2.access)
	}

	detail, err := p.CheckIn(ctx, acc)
	if err != nil {
		t.Fatalf("checkin should treat 10001 as done, got %v", err)
	}
	if !strings.Contains(detail, "already") {
		t.Fatalf("unexpected checkin detail: %s", detail)
	}
}

func TestWorkbuddyNotLoggedIn(t *testing.T) {
	p := NewWorkbuddy(WorkbuddyConfig{ID: "wb", Endpoint: "http://127.0.0.1:1"})
	_, err := p.cred(context.Background(), &Account{Name: "ghost"})
	if !IsAuth(err) {
		t.Fatalf("want ErrAuth when no credential, got %v", err)
	}
	if !strings.Contains(err.Error(), "freetokens login") {
		t.Fatalf("error should point at login command: %v", err)
	}
}

func TestWorkbuddyUsage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/billing/meter/get-user-resource-summary", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-1" {
			http.Error(w, `{"code":401}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"SubscriptionPackageName": "免费版",
			"Packages": []any{
				map[string]any{"PackageCode": "free", "CycleTotalCapacity": 500, "CycleRemainCapacity": "120.5"},
				map[string]any{"PackageCode": "gift", "CycleTotalCapacity": 0, "CycleRemainCapacity": 0},
			},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := NewWorkbuddy(WorkbuddyConfig{ID: "wb", Endpoint: srv.URL})
	acc := &Account{Name: "me"}
	p.mu.Lock()
	p.creds[acc] = &wbCred{access: "at-1", expire: time.Now().Add(time.Hour)}
	p.mu.Unlock()

	info, err := p.Usage(context.Background(), acc)
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if info.Quota != 500 || info.Used != 379.5 || info.Unit != "credits" || info.ResetText != "免费版" {
		t.Fatalf("unexpected usage: %+v", info)
	}
}

func TestWorkbuddyUsageNoPackages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	}))
	t.Cleanup(srv.Close)
	p := NewWorkbuddy(WorkbuddyConfig{ID: "wb", Endpoint: srv.URL})
	acc := &Account{Name: "me"}
	p.mu.Lock()
	p.creds[acc] = &wbCred{access: "at-1", expire: time.Now().Add(time.Hour)}
	p.mu.Unlock()
	if _, err := p.Usage(context.Background(), acc); err == nil {
		t.Fatal("want error when summary has no packages")
	}
}
