package shop

import (
	"crypto/rand"
	"encoding/json"
	"log"
	"time"
)

// Одна монотонная шкала для HTTP и потребителя. После рестарта меняются
// и начало отсчёта, и идентификатор, даже если ОС повторно выдала тот же PID.
var (
	processStart = time.Now()
	processID    = rand.Text()
)

type eventMetric struct {
	Version   int    `json:"v"`
	Kind      string `json:"kind"`
	ProcessID string `json:"process_id"`
	EventID   string `json:"event_id"`
	TopupID   string `json:"topup_id"`
	PaymentID string `json:"payment_id"`
	StartedAt string `json:"started_at"`
	StartedNS int64  `json:"started_ns"`
	Reason    string `json:"reason"`
}

func (e Delivery) metric(kind string, start time.Time, reason string) eventMetric {
	return eventMetric{
		Version: 1, Kind: kind, ProcessID: processID, Reason: reason,
		EventID: e.EventID, TopupID: e.Payment.TopupID, PaymentID: e.Payment.PaymentID,
		StartedAt: start.UTC().Format(time.RFC3339Nano), StartedNS: start.Sub(processStart).Nanoseconds(),
	}
}

// LogDelivery принимает только проверенное событие или пустой Delivery.
func (e Delivery) LogDelivery(start, ack time.Time, requestID string, status int, duplicate bool, reason string) {
	writeMetric(struct {
		eventMetric
		RequestID  string `json:"request_id"`
		AckAt      string `json:"ack_at"`
		AckNS      int64  `json:"ack_ns"`
		HTTPStatus int    `json:"http_status"`
		Duplicate  bool   `json:"duplicate"`
	}{
		eventMetric: e.metric("delivery", start, reason),
		RequestID:   requestID, HTTPStatus: status, Duplicate: duplicate,
		AckAt: ack.UTC().Format(time.RFC3339Nano), AckNS: ack.Sub(processStart).Nanoseconds(),
	})
}

func (e Delivery) logProcessing(start, finish time.Time, result, reason string) {
	writeMetric(struct {
		eventMetric
		FinishedAt string `json:"finished_at"`
		FinishedNS int64  `json:"finished_ns"`
		Result     string `json:"result"`
	}{
		eventMetric: e.metric("processing", start, reason),
		FinishedAt:  finish.UTC().Format(time.RFC3339Nano), FinishedNS: finish.Sub(processStart).Nanoseconds(),
		Result: result,
	})
}

func writeMetric(record any) {
	data, err := json.Marshal(record)
	if err != nil {
		log.Print("shop metric_encoding_failed")
		return
	}
	log.Printf("stage10 %s", data)
}
