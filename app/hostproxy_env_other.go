//go:build !windows

package app

func envAdapter() Adapter { return nil }
