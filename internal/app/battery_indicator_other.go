//go:build !linux

package app

import "context"

func watchIndicatorLEDs(context.Context, string) <-chan struct{} { return nil }

func pauseUFIBatteryIndicator() (func(), error) { return func() {}, nil }
