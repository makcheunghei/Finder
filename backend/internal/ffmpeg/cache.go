// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

package ffmpeg

import (
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/cache"
)

var (
	MediaCache           = cache.NewCache[[]utils.SubtitleTrack](24 * time.Hour) // subtitle track lists from ffprobe
	SubtitleContentCache = cache.NewCache[string](24 * time.Hour)                // extracted embedded subtitle content
	MetadataCache        = cache.NewCache[float64](24 * time.Hour)               // media duration from ffprobe
)
