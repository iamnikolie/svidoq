package datasource

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryBusy(t *testing.T) {
	old := busyWaits
	busyWaits = []time.Duration{time.Millisecond, time.Millisecond}

	t.Cleanup(func() { busyWaits = old })

	full, denied := errors.New("full"), errors.New("denied")
	busy := func(err error) bool { return errors.Is(err, full) }

	for _, c := range []struct {
		name    string
		answers []error
		want    error
		calls   int
	}{
		{"free at once", []error{nil}, nil, 1},
		{"free after a wait", []error{full, nil}, nil, 2},
		{"never free", []error{full, full, full}, full, 3},
		{"another error is not retried", []error{denied}, denied, 1},
	} {
		calls := 0
		err := RetryBusy(context.Background(), busy, func() error { calls++; return c.answers[calls-1] })

		if !errors.Is(err, c.want) || calls != c.calls {
			t.Errorf("%s: got %v after %d calls", c.name, err, calls)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	busyWaits = []time.Duration{time.Hour}

	if err := RetryBusy(ctx, busy, func() error { return full }); !errors.Is(err, full) {
		t.Errorf("cancelled: got %v", err)
	}
}
