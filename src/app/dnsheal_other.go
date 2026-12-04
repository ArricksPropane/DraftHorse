//go:build !windows

package main

// flushDNSResolverCache is a no-op off Windows (dev/test builds only).
func flushDNSResolverCache() error { return nil }
