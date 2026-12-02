//go:build !linux && !darwin

package fileutils

import "os"

func ReadCopyAttributes(_ *os.Root, _ string) (map[string][]byte, error)  { return nil, nil }
func WriteCopyAttributes(_ *os.Root, _ string, _ map[string][]byte) error { return nil }
