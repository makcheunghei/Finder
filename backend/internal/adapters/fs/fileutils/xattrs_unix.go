//go:build linux || darwin

package fileutils

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Pin the checked parent. All final-component attribute operations are no-follow,
// including when a resumed job encounters a symbolic link.
type attributeFile struct {
	parent *os.File
	name   string
	fd     int
}

func openAttributeFile(root *os.Root, rel string) (attributeFile, error) {
	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return attributeFile{}, err
	}
	a := attributeFile{parent: parent, name: filepath.Base(rel), fd: -1}
	err = a.open()
	if err != nil {
		parent.Close()
	}
	return a, err
}
func (a attributeFile) close() {
	if a.fd >= 0 {
		unix.Close(a.fd)
	}
	a.parent.Close()
}

func readAttributeBytes(read func([]byte) (int, error)) ([]byte, error) {
	for attempt := 0; attempt < 4; attempt++ {
		n, err := read(nil)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return []byte{}, nil
		}
		value := make([]byte, n)
		n, err = read(value)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return value[:n], nil
	}
	return nil, errors.New("讀取期間延伸屬性持續改變")
}

func (a attributeFile) attributes() (map[string][]byte, error) {
	names, err := readAttributeBytes(a.list)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var attrs map[string][]byte
	for _, name := range strings.Split(string(names), "\x00") {
		if name == "" || !copyableAttribute(name) {
			continue
		}
		value, err := readAttributeBytes(func(b []byte) (int, error) { return a.get(name, b) })
		if err != nil {
			return nil, fmt.Errorf("%w（讀取 %s）: %w", ErrCopyAttributes, name, err)
		}
		if attrs == nil {
			attrs = make(map[string][]byte)
		}
		attrs[name] = value
	}
	return attrs, nil
}
func ReadCopyAttributes(root *os.Root, rel string) (map[string][]byte, error) {
	a, err := openAttributeFile(root, rel)
	if err != nil {
		return nil, err
	}
	defer a.close()
	return a.attributes()
}
func WriteCopyAttributes(root *os.Root, rel string, want map[string][]byte) error {
	a, err := openAttributeFile(root, rel)
	if err != nil {
		return err
	}
	defer a.close()
	actual, err := a.attributes()
	if err != nil {
		return err
	}
	for name, value := range want {
		if old, ok := actual[name]; ok && bytes.Equal(value, old) {
			continue
		}
		if err = a.set(name, value); err != nil {
			return fmt.Errorf("%w（寫入 %s）: %w", ErrCopyAttributes, name, err)
		}
	}
	for name := range actual {
		if _, ok := want[name]; !ok {
			if err = a.remove(name); err != nil {
				return fmt.Errorf("%w（更新 %s）: %w", ErrCopyAttributes, name, err)
			}
		}
	}
	return nil
}
