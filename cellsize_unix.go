//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// terminalCellSize asks the terminal how big a cell is, to keep pictures in
// proportion.
func terminalCellSize() cellSize {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Xpixel == 0 || ws.Ypixel == 0 || ws.Col == 0 || ws.Row == 0 {
		return cellSize{}
	}
	return cellSize{float64(ws.Xpixel) / float64(ws.Col), float64(ws.Ypixel) / float64(ws.Row)}
}
