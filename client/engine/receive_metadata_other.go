//go:build !darwin || !cgo

package engine

import (
	"errors"
	"os"
)

func checkReceiveMetadata(f *os.File) error {
	_, safe, err := codexSignature(f)
	if err != nil {
		return err
	}
	if !safe {
		return errors.New("原件有特殊链接或正在写入，请先另存或接收到新目录")
	}
	info, err := f.Stat()
	if err == nil && info.Mode().Perm()&0200 == 0 {
		return errors.New("原件为只读文件，已保留")
	}
	return err
}
