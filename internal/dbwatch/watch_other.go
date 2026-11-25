//go:build !linux

package dbwatch

import "context"

func Watch(context.Context, string) <-chan struct{} { return nil }
