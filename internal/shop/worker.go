package shop

import (
	"context"
	"log"
	"math/rand/v2"
	"sync"
	"time"
)

// Run запускается один раз на процесс. Оба обработчика читают сохранённую
// очередь сразу после старта. Сигналы лишь сокращают задержку между опросами.
func (s *Shop) Run(ctx context.Context) error {
	var workers sync.WaitGroup
	workers.Go(func() { consume(ctx, "inbox", s.events, s.process) })
	workers.Go(func() { consume(ctx, "issues", s.issues, s.diagnose) })
	workers.Wait()
	return nil
}

func signal(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func consume(ctx context.Context, name string, wake <-chan struct{}, work func(context.Context) (bool, error)) {
	failures := 0
	for ctx.Err() == nil {
		worked, err := work(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			delay := retryDelay(failures)
			log.Printf("shop queue=%s db_error retry_in=%s", name, delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		failures = 0
		if !worked {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

func retryDelay(failures int) time.Duration {
	if failures%3 == 0 {
		return 30 * time.Second
	}
	base := 200 * time.Millisecond << ((failures - 1) % 3)
	return base + time.Duration(rand.Int64N(int64(base/10)))
}
