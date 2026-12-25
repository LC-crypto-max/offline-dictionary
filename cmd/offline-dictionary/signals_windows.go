//go:build windows

package main

import "os"

func notifyReloadSignal() (<-chan os.Signal, func()) {
	return nil, func() {}
}
