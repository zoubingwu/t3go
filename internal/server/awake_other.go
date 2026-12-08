//go:build !windows

package server

import "context"

func inhibitWindowsSleep(context.Context) {}
