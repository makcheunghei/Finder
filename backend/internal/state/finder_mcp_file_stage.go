package state

// FinderMCPPrivateFileStaging returns the configured private staging location
// outside every Finder source. Publication must still require a same-mount rename.
func FinderMCPPrivateFileStaging(source string) (string, error) {
	return finderVault(source)
}
