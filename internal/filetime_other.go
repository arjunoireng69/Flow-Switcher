//go:build !windows

package internal

import (
	"os"
	"time"
)

func SetFileOrderedTimes(path string, ts time.Time) {
	_ = os.Chtimes(path, ts, ts)
}
