//go:build windows

package main

import (
	"fmt"

	"golang.org/x/sys/windows"
)

var procDnsFlushResolverCache = windows.NewLazySystemDLL("dnsapi.dll").NewProc("DnsFlushResolverCache")

// flushDNSResolverCache calls dnsapi!DnsFlushResolverCache — the API behind
// `ipconfig /flushdns`. It returns a BOOL; it needs no elevation.
func flushDNSResolverCache() error {
	if err := procDnsFlushResolverCache.Find(); err != nil {
		return err
	}
	r, _, callErr := procDnsFlushResolverCache.Call()
	if r == 0 {
		return fmt.Errorf("DnsFlushResolverCache: %v", callErr)
	}
	return nil
}
