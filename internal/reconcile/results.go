package reconcile

import (
	"context"
	"errors"
	"slices"
	"time"

	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/shop"
)

func (r *cycle) accept(ctx context.Context, result attemptResult) error {
	r.inFlight--
	b := result.batch
	b.busy = false

	// An operator pause outlives this HTTP call and cycle. Save it before
	// recording outcomes or scheduling any new operator work.
	if !result.retryAt.IsZero() {
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), storageTimeout)
		err := r.persistPause(save, result)
		cancel()
		if err != nil {
			r.logAttempt(result, time.Time{})
			return err
		}
	}
	var retryAt time.Time
	defer func() { r.logAttempt(result, retryAt) }()
	if ctx.Err() != nil {
		return nil
	}
	write, cancel := storageContext(ctx)
	defer cancel()

	if result.createID != "" {
		record := shop.RunResult{Payment: &result.payment}
		if result.err != nil {
			record = shop.RunResult{Problem: "create_failed"}
		} else if result.payment.TopupID != result.createID {
			record = shop.RunResult{Problem: "payment_mismatch"}
		}
		if err := r.session.Record(write, result.createID, record); err != nil {
			return err
		}
	} else {
		if result.err == nil {
			if err := r.applyLookup(ctx, write, b, result.lookup); err != nil {
				return err
			}
			result.incomplete = len(b.ids) != 0
		}
		if len(b.ids) != 0 {
			switch {
			case result.rejected || b.attempt == maxAttempts:
				r.reason = "lookup_attempts_exhausted"
				problem := "lookup_failed"
				if result.rejected {
					problem = "lookup_rejected"
				} else if result.incomplete {
					problem = "lookup_incomplete"
				}
				for _, id := range b.ids {
					if ctx.Err() != nil {
						return nil
					}
					if err := r.session.Record(write, id, shop.RunResult{Problem: problem}); err != nil {
						return err
					}
				}
				b.ids = nil
			case r.reason == "":
				b.retryAt = result.finished.Add(retryDelay(b.attempt))
				retryAt = b.retryAt
			}
		}
	}
	if len(b.ids) == 0 && len(b.creates) == 0 {
		i := slices.Index(r.batches, b)
		r.batches = slices.Delete(r.batches, i, i+1)
	}
	return nil
}

type lookupMatch struct {
	count   int
	payment *operator.Payment
}

func (r *cycle) applyLookup(budget, ctx context.Context, b *batch, found operator.LookupResult) error {
	matches := make(map[string]lookupMatch, len(b.ids))
	for _, id := range b.ids {
		matches[id] = lookupMatch{}
	}
	type link struct{ ref, paymentID string }
	unexpected := make(map[link]bool)
	recordUnexpected := func(ref, paymentID string) error {
		if budget.Err() != nil {
			return nil
		}
		pair := link{ref, paymentID}
		if unexpected[pair] {
			return nil
		}
		unexpected[pair] = true
		return r.session.Unexpected(ctx, ref, paymentID)
	}

	refs := make(map[string]string, len(found.Payments))
	conflicting := make(map[string]bool)
	for i := range found.Payments {
		p := &found.Payments[i]
		if p.PaymentID != "" {
			if prev, exists := refs[p.PaymentID]; exists && prev != p.TopupID {
				conflicting[p.PaymentID] = true
			}
			refs[p.PaymentID] = p.TopupID
		}
		match, requested := matches[p.TopupID]
		if !requested {
			if err := recordUnexpected(p.TopupID, p.PaymentID); err != nil {
				return err
			}
			continue
		}
		match.count++
		match.payment = p
		matches[p.TopupID] = match
	}
	for _, id := range found.Absent {
		match, requested := matches[id]
		if !requested {
			if err := recordUnexpected(id, ""); err != nil {
				return err
			}
			continue
		}
		match.count++
		matches[id] = match
	}

	remaining := b.ids[:0]
	for _, id := range b.ids {
		if budget.Err() != nil {
			return nil
		}
		match := matches[id]
		switch {
		case match.count == 0:
			remaining = append(remaining, id)
		case match.count > 1 || match.payment != nil && conflicting[match.payment.PaymentID]:
			if err := r.session.Record(ctx, id, shop.RunResult{Problem: "ambiguous_lookup"}); err != nil {
				return err
			}
		case match.payment != nil:
			if err := r.session.Record(ctx, id, shop.RunResult{Payment: match.payment}); err != nil {
				return err
			}
		default:
			args, err := r.session.PrepareResume(ctx, id)
			if errors.Is(err, shop.ErrStaleAbsent) {
				remaining = append(remaining, id)
				continue
			}
			if err != nil {
				return err
			}
			if args != nil {
				b.creates = append(b.creates, *args)
			}
		}
	}
	b.ids = remaining
	return nil
}
