//go:build !darwin && !linux

package web

import (
	"io/fs"
	"os"
)

func finderMCPFileOpenDirectory(string) (*os.File, error) {
	return nil, errMCPFileUnsupported
}

func finderMCPFileOpenRegular(*os.File, string) (*os.File, error) {
	return nil, errMCPFileUnsupported
}

func finderMCPFileCreateStage(*os.File, string) (*os.File, error) {
	return nil, errMCPFileUnsupported
}

func finderMCPFileRemoveStage(*os.File, string) {}

func finderMCPFileRequireAbsent(*os.File, string) error {
	return errMCPFileUnsupported
}

func finderMCPFileReplace(*os.File, string, *os.File, string) error {
	return errMCPFileUnsupported
}

func finderMCPFilePreserveMetadata(*os.File, *os.File, fs.FileInfo) error {
	return errMCPFileUnsupported
}

func finderMCPFileIdentity(fs.FileInfo) (uint64, uint64, int64, int64, bool) {
	return 0, 0, 0, 0, false
}
