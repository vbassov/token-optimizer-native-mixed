package dbcore

import (
	"os"
)

func ExExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
