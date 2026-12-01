//go:build !linux && !darwin

package server

import "os"

func proofDevice(string) (uint64, bool)              { return 0, false }
func proofStamp(string, *os.File) (chunkStamp, bool) { return chunkStamp{}, false }
