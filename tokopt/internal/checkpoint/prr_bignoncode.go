package checkpoint

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type BnResult struct {
	Reason, Context           string
	OrigTokens, PreviewTokens int64
}

// PrrBig is a planned try_big_noncode_read: the archive is always written;
// res != nil: the preview is then served.
type PrrBig struct {
	Kind, Key, SafeContent, SafePath, Name string
	OrigChars                              int
	Size                                   int64
	Res                                    *BnResult
	Savings                                *PrrSavings
	Decision                               pyx.JsonObj
	StdoutJSON                             string
}
