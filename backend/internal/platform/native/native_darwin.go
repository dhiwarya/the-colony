//go:build darwin

// Package native picks the platform implementation for this OS.
package native

import (
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/darwin"
)

// New returns this machine's platform.
func New() platform.Platform { return darwin.New() }
