// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

// Package testutil holds helpers shared by test binaries. It must not be
// imported by production code.
package testutil

import (
	"log"
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

// Main lowers the bcrypt cost before running the package's tests. Under the
// race detector a single bcrypt hash at the default cost takes most of a
// second, which dominates any test that creates a user (state.Initialize runs
// QuickSetup, so every fresh database pays it). Call it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testutil.Main(m)) }
//
// It also quiets INFO/DEBUG/WARN logger output so failures are readable.
// Set FILEBROWSER_TEST_LOG=1 to keep normal logging.
func Main(m *testing.M) int {
	utils.BcryptCost = bcrypt.MinCost
	QuietLogging()
	return m.Run()
}

// QuietLogging sends only error/fatal lines to the null device. Safe to call
// multiple times; no-ops when FILEBROWSER_TEST_LOG is set.
func QuietLogging() {
	if os.Getenv("FILEBROWSER_TEST_LOG") != "" {
		return
	}
	logger.Reset()
	if err := logger.AddOutput(logger.Config{
		Levels:   "error|fatal",
		Output:   "stdout",
		NoColors: true,
	}); err != nil {
		log.Println("[ERROR] Failed to set up quiet test logger:", err)
	}
}
