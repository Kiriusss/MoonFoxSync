//go:build darwin && cgo

package engine

import "os"

func checkReceiveMetadata(f *os.File) error { return checkDeleteMetadata(f) }
