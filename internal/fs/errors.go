package fs

import "errors"

// ErrSourceUnavailable wraps a failure to open a copy's source, so callers
// can tell it from a change at the destination.
var ErrSourceUnavailable = errors.New("open source")

// ErrOriginalRetained marks an operation that did change the destination
// but kept the entry it displaced under a holding name (the replacement was
// published, or a restore failed). It is never a no-op, whatever else the
// error wraps.
var ErrOriginalRetained = errors.New("original retained")
