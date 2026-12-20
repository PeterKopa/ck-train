package main

import "testing"

func TestValidateListenAddressAcceptsLoopbackHosts(t *testing.T) {
	t.Parallel()

	addresses := []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"}
	for _, addr := range addresses {
		addr := addr
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			if err := validateListenAddress(addr); err != nil {
				t.Fatalf("expected %q to be accepted, got %v", addr, err)
			}
		})
	}
}

func TestValidateListenAddressRejectsNonLoopbackHosts(t *testing.T) {
	t.Parallel()

	addresses := []string{"0.0.0.0:8080", "192.168.1.10:8080", "example.test:8080", ":8080"}
	for _, addr := range addresses {
		addr := addr
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			if err := validateListenAddress(addr); err == nil {
				t.Fatalf("expected %q to be rejected", addr)
			}
		})
	}
}