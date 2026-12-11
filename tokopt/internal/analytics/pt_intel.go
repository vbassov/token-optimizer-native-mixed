package analytics

import (
	"crypto/sha256"
	"encoding/hex"
)

// PtSHA256Hex is hashlib.sha256(s.encode("utf-8")).hexdigest().
func PtSHA256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
