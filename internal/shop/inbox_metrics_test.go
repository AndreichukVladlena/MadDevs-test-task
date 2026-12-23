package shop

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"
)

func TestInboxMeasurements(t *testing.T) {
	f := setup(t)
	p := f.create("measure", 10000, 201)
	e := f.event(p, "succeeded")
	f.accept(e, false)
	f.accept(e, true)

	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	var processID string
	check := func(s *Shop, event Delivery, result, reason string) {
		t.Helper()
		logs.Reset()
		before := time.Now()
		if worked, err := s.process(f.ctx); err != nil || !worked {
			t.Fatal(worked, err)
		}
		after := time.Now()
		_, rest, found := strings.Cut(logs.String(), "stage10 ")
		raw, tail, _ := strings.Cut(rest, "\n")
		var m map[string]any
		if !found || strings.Contains(tail, "stage10 ") || json.Unmarshal([]byte(raw), &m) != nil || len(m) != 12 {
			t.Fatal("expected one processing record with only safe fields")
		}
		if processID == "" {
			processID, _ = m["process_id"].(string)
		}
		if m["v"] != 1.0 || m["kind"] != "processing" || processID == "" || m["process_id"] != processID ||
			m["event_id"] != event.EventID || m["topup_id"] != p.TopupID || m["payment_id"] != p.PaymentID ||
			m["result"] != result || m["reason"] != reason {
			t.Fatal("incorrect processing metadata")
		}
		start, err := time.Parse(time.RFC3339Nano, m["started_at"].(string))
		end, endErr := time.Parse(time.RFC3339Nano, m["finished_at"].(string))
		if err != nil || endErr != nil || start.Location() != time.UTC || end.Location() != time.UTC ||
			start.Before(before) || end.Before(start) || end.After(after) ||
			m["started_ns"].(float64) < 0 || m["finished_ns"].(float64) < m["started_ns"].(float64) {
			t.Fatal("incorrect processing interval")
		}
	}

	check(f.fail(&failingConnector{failSQL: "UPDATE shop.inbox SET processed_at"}), e, "error", "processing_failed")
	f.money(0, 0)
	f.exec("UPDATE shop.inbox SET next_try_at=now() WHERE event_id=$1", e.EventID)
	check(f.Shop, e, "credited", "")
	copy := f.event(p, "succeeded")
	f.accept(copy, false)
	check(f.Shop, copy, "duplicate", "")
	conflict := f.event(p, "failed")
	f.accept(conflict, false)
	check(f.Shop, conflict, "conflict", "final_state_conflict")
	if worked, err := f.diagnose(f.ctx); err != nil || !worked {
		t.Fatal(worked, err)
	}
	unknown := f.event(p, "succeeded")
	f.accept(unknown, false)
	check(f.fail(&failingConnector{loseCommit: true}), unknown, "error", "commit_failed")
	f.check("SELECT result='duplicate' FROM shop.inbox WHERE event_id=$1", unknown.EventID)
	f.money(10000, 1)
	logs.Reset()
	if worked, err := f.process(f.ctx); err != nil || worked || strings.Contains(logs.String(), "stage10 ") {
		t.Fatal("idle poll recorded as work", worked, err)
	}
}
