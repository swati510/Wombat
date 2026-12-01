package checkpoint

import (
	"fmt"
	"os"
	"syscall"
)

func changeStamp(info os.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d.%d", st.Ino, st.Ctimespec.Sec, st.Ctimespec.Nsec)
}
