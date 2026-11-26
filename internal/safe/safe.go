// Package safe keeps a panic in one goroutine from taking down the service (SPEC 11).
package safe

import (
	"log"
	"runtime/debug"
)

// Do runs fn and logs a panic instead of propagating it. It reports whether fn panicked.
func Do(name string, fn func()) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			log.Printf("%s: panic: %v\n%s", name, r, debug.Stack())
		}
	}()
	fn()
	return false
}

// Go starts fn in a goroutine with panic protection.
func Go(name string, fn func()) {
	go Do(name, fn)
}
