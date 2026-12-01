//go:build !linux && !darwin

package checkpoint

import "os"

// changeStamp is unavailable here, so unchanged-tree detection is off and
// every snapshot is taken.
func changeStamp(os.FileInfo) string { return "" }
