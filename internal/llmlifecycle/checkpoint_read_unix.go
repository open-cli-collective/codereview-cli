//go:build unix

package llmlifecycle

import "golang.org/x/sys/unix"

const checkpointReadFlags = unix.O_NONBLOCK | unix.O_NOFOLLOW
