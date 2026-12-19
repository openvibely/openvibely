package main

import "os"

func init() {
	// Desktop tests (including native UI helper processes) exercise navigation
	// and authentication, not guest provisioning. Apply this before any test
	// starts a backend, regardless of the caller's shell or CI environment.
	if err := os.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "true"); err != nil {
		panic(err)
	}
}
