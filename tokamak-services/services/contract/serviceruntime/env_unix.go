//go:build !windows

package serviceruntime

import "os"

func setenv(key, value string) error {
	return os.Setenv(key, value)
}
