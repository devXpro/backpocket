package update

import "errors"

// Errors of the updater's actions.
var (
	ErrBusy           = errors.New("a check or an install is running")
	ErrNoUpdate       = errors.New("no update to install: check first")
	ErrVersionChanged = errors.New("the update on offer is another version now")
	ErrChannel        = errors.New(`channel must be "stable" or "beta"`)
)
