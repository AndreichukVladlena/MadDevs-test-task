package mockapi

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// Обычный клиент мока ждёт 1 с, сервер закрывает запись через 5 с.
	lookupTimeout     = 2 * time.Second
	createWaitTimeout = 4 * time.Second
)

type faultProfile struct {
	CreateReply       string `json:"create_reply"`
	Lookup            string `json:"lookup"`
	AfterBatches      int64  `json:"after_batches"`
	RetryAfterSeconds *int64 `json:"retry_after_seconds"`
	DeliveryRetry     bool   `json:"delivery_retry"`
}

type faultState struct {
	mu         sync.Mutex
	profile    *faultProfile
	successful int64
	inFlight   int64
	changed    chan struct{}
	resume     chan struct{}
}

func newFaultState() faultState {
	return faultState{profile: &faultProfile{CreateReply: "normal", Lookup: "normal", DeliveryRetry: true}}
}

func (a *api) setFaults(w http.ResponseWriter, r *http.Request) {
	var p faultProfile
	if !readCommand(w, r, &p, "create_reply", "lookup", "after_batches", "retry_after_seconds", "delivery_retry") {
		return
	}
	if !slices.Contains([]string{"normal", "disconnect", "wait"}, p.CreateReply) ||
		!slices.Contains([]string{"normal", "timeout", "unavailable", "limited", "omit_last"}, p.Lookup) ||
		p.AfterBatches < 0 || (p.RetryAfterSeconds != nil && *p.RetryAfterSeconds < 0) {
		writeError(w, 400, "invalid_request")
		return
	}
	a.faults.replace(&p)
	writeJSON(w, 200, p)
}

func (s *faultState) replace(p *faultProfile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile = p
	s.successful = 0
	s.inFlight = 0
	s.notifyLookups()
	if p.CreateReply == "normal" && s.resume != nil {
		close(s.resume)
		s.resume = nil
	}
}

func (s *faultState) createAction() (string, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.profile.CreateReply == "wait" && s.resume == nil {
		s.resume = make(chan struct{})
	}
	return s.profile.CreateReply, s.resume
}

func (s *faultState) lookupAction(ctx context.Context) (*faultProfile, string) {
	for {
		s.mu.Lock()
		p := s.profile
		remaining := p.AfterBatches - s.successful
		if p.Lookup == "normal" || remaining == 0 {
			s.mu.Unlock()
			return p, p.Lookup
		}
		if s.inFlight < remaining {
			s.inFlight++
			s.mu.Unlock()
			return p, "normal"
		}

		// Последние места до порога заняты запросами, чей исход пока неизвестен.
		if s.changed == nil {
			s.changed = make(chan struct{})
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ""
		case <-changed:
		}
	}
}

func (s *faultState) completeLookup(p *faultProfile, success bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Завершение запроса от старого профиля не учитывается после сброса.
	if s.profile != p {
		return
	}
	s.inFlight--
	if success {
		s.successful++
	}
	s.notifyLookups()
}

func (s *faultState) notifyLookups() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *faultState) deliveryRetry() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.profile.DeliveryRetry
}

func waitFor(ctx context.Context, resume <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-resume:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}
