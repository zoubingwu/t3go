//go:build !windows && !linux && !darwin

package server

import "os"

func cliFileTimes(_ string, _ os.FileInfo) (any, any) { return 0, nil }
