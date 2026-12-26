package datasource

import (
	"context"
	"time"
)

// busyWaits are the pauses between attempts to connect to a server that is at
// its connection limit. Such a limit is often a few per login, and svidoq's
// connections last about a second, so a short wait is usually all it takes.
var busyWaits = []time.Duration{
	200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond,
}

// RetryBusy runs connect, again after a pause while busy says the server
// refused only for lack of a free connection. It gives up with the last error
// after a few seconds, or when ctx ends.
func RetryBusy(ctx context.Context, busy func(error) bool, connect func() error) error {
	for _, wait := range busyWaits {
		err := connect()
		if err == nil || !busy(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}

	return connect()
}
