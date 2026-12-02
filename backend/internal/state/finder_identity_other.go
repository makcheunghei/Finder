//go:build !darwin && !linux

package state

import "os"

func finderIdentity(fi os.FileInfo) (string, string, error) { return "", "", ErrFinderOffline }
