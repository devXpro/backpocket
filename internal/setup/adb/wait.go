package adb

import (
	"context"
	"errors"
	"time"
)

// Why the router didn't show up in adb.
var (
	// ErrNoDevice: nothing new appeared. Most often a charge-only cable; on
	// Windows also a missing driver.
	ErrNoDevice = errors.New("the router didn't show up over USB")
	// ErrNoPermission: the router is there but this user may not open it
	// (Linux without a udev rule).
	ErrNoPermission = errors.New("the router is there, but this computer doesn't let us open it")
	// ErrUnauthorized: adb waits for a confirmation on the device.
	ErrUnauthorized = errors.New("the router didn't accept this computer")
	// ErrSeveral: more than one new device appeared; we don't guess.
	ErrSeveral = errors.New("several new USB devices appeared")
)

// Snapshot returns the serials adb sees now, to tell the router apart from
// phones that were already plugged in.
func (t Tool) Snapshot(ctx context.Context) (map[string]bool, error) {
	devs, err := t.Devices(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, d := range devs {
		seen[d.Serial] = true
	}
	return seen, nil
}

// WaitForRouter polls adb until a device that wasn't in before is ready, or
// the timeout passes. A device in a bad state is reported only at the end,
// since states settle within seconds.
func (t Tool) WaitForRouter(ctx context.Context, before map[string]bool, timeout, poll time.Duration) (string, error) {
	deadline := time.After(timeout)
	last := ErrNoDevice
	for {
		devs, err := t.Devices(ctx)
		if err == nil {
			last = ErrNoDevice
			var ready []string
			for _, d := range devs {
				if before[d.Serial] {
					continue
				}
				switch d.State {
				case "device":
					ready = append(ready, d.Serial)
				case "no permissions":
					last = ErrNoPermission
				case "unauthorized":
					last = ErrUnauthorized
				}
			}
			switch len(ready) {
			case 0:
			case 1:
				return ready[0], nil
			default:
				return "", ErrSeveral
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline:
			return "", last
		case <-time.After(poll):
		}
	}
}
