//go:build !linux

package bandwidth

import "os"

func fileGeneration(_ *os.File) string { return "" }
