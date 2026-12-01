package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
)

// Ask the destination filesystem about candidate aliases. This honors
// case-sensitive APFS and per-directory Windows case sensitivity.
func checkRestoreNameGroups(ctx context.Context, local, parent string, groups map[string][]string) error {
	if len(groups) == 0 {
		return nil
	}
	probe, err := os.MkdirTemp(local, ".moonfox-name-test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(probe)
	for _, names := range groups {
		for i, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := filepath.Join(probe, name)
			file, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if errors.Is(err, os.ErrExist) {
				id, e := os.Stat(candidate)
				if e != nil {
					return e
				}
				for _, previous := range names[:i] {
					existing, e := os.Stat(filepath.Join(probe, previous))
					if e != nil {
						return e
					}
					if os.SameFile(id, existing) {
						return fmt.Errorf("目标卷无法同时保存 %q 和 %q。可分别取回这两个文件、使用网页下载便携 ZIP，或恢复到区分这些文件名的卷", path.Join(parent, previous), path.Join(parent, name))
					}
				}
			}
			if err != nil {
				return err
			}
			if err = file.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}
