package checkpoint

// PrrCodemapNote is a decided note_read.
type PrrCodemapNote struct {
	Pending string  // <snap>/codemap/pending.json
	Expired bool    // the window closed: the file is deleted
	Ids     []int64 // lookups that covered this file
	Path    string
}
