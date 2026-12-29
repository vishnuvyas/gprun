//go:build !darwin

package main

// preventSleep is a no-op off macOS.
func preventSleep() (stop func(), ok bool) { return func() {}, false }
