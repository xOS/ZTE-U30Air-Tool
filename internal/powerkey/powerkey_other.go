//go:build !android

package powerkey

import "context"

func (*Control) Run(context.Context) error { return nil }
