//go:build !windows

package main

// systemDNSServers is empty off Windows (dev/test builds only): the
// fallback then logs and returns the original error.
func systemDNSServers() ([]dnsServer, error) { return nil, nil }
