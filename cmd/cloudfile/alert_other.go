//go:build !windows && !darwin

package main

import (
	"fmt"
	"os"
)

// alertFatal 非图形平台只写 stderr。
func alertFatal(title, msg string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, msg)
}

// alertChoice 无图形平台只有 stderr 提示，视为放弃。
func alertChoice(title, msg, cancel, ok string) string {
	fmt.Fprintf(os.Stderr, "%s: %s（%s / %s）\n", title, msg, cancel, ok)
	return cancel
}
