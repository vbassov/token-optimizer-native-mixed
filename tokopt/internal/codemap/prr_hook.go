package codemap

// PrrWhy is the reason the current call was skipped ("" = none noted).
var PrrWhy string

// PrrHandOff notes a reason unless a more specific one is already set.
func PrrHandOff(reason string) {
	if PrrWhy == "" {
		PrrWhy = reason
	}
}
