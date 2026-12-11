package platform

// fsx_json.go: the one JSON file reader. Every reader of a JSON file
// (settings, config, ledgers, price tables, plugin registries) takes the same
// steps: stat, size cap, read, optional UTF-8 BOM, UTF-8 check, pyx.JsonLoads
// (json.loads rules). What differs per caller is what it does with each
// outcome, so ReadJSONFile reports the outcome and leaves that to the caller.

import (
	"bytes"
	"errors"
	"os"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The outcome of ReadJSONFile.
const (
	JsonFileMissing    = iota // stat fails (Path.exists() False)
	JsonFileNotRegular        // exists, not a regular file
	JsonFileReadError         // open/read raised OSError (err holds it)
	JsonFileBadUTF8           // UnicodeDecodeError (a ValueError)
	JsonFileBadJSON           // json.JSONDecodeError (a ValueError), a BOM without stripBOM included
	JsonFileOK
	jsonFileTooBig // larger than maxBytes; nothing was read
	JsonFileUnsure // pyx.JsonLoads cannot judge the text (pyx.ErrPyJSONUnsure)
)

type jsonFile struct {
	State int
	V     any   // pyx.JsonLoads value when state == JsonFileOK
	Err   error // the read error when state == JsonFileReadError
}

// JsonFileMax is the cap of the quality and settings readers (PtQReadJSON).
const JsonFileMax = 8 << 20

type JsonFileOpts struct {
	MaxBytes int64 // 0: no cap
	stripBOM bool  // encoding="utf-8-sig": a leading BOM is dropped
	shared   bool  // read through ReadFileShared (never blocks a writer's replace)
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ReadJSONFile reads and decodes the JSON file at path. Text mode's newline
// translation is not applied: it cannot change what json.loads accepts (raw
// CR/LF are whitespace or invalid control characters either way).
func ReadJSONFile(path string, o JsonFileOpts) jsonFile {
	st, err := os.Stat(path)
	if err != nil {
		return jsonFile{State: JsonFileMissing}
	}
	if !st.Mode().IsRegular() {
		return jsonFile{State: JsonFileNotRegular}
	}
	if o.MaxBytes > 0 && st.Size() > o.MaxBytes {
		return jsonFile{State: jsonFileTooBig}
	}
	var data []byte
	if o.shared {
		data, err = ReadFileShared(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return jsonFile{State: JsonFileReadError, Err: err}
	}
	if o.MaxBytes > 0 && int64(len(data)) > o.MaxBytes {
		return jsonFile{State: jsonFileTooBig} // grew between the stat and the read
	}
	if bytes.HasPrefix(data, utf8BOM) {
		if !o.stripBOM {
			return jsonFile{State: JsonFileBadJSON} // json.loads: "Unexpected UTF-8 BOM"
		}
		data = data[len(utf8BOM):]
	}
	if !utf8.Valid(data) {
		return jsonFile{State: JsonFileBadUTF8}
	}
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONDecode) {
			return jsonFile{State: JsonFileBadJSON}
		}
		return jsonFile{State: JsonFileUnsure}
	}
	return jsonFile{State: JsonFileOK, V: v}
}

// jsonPlain turns a pyx.JsonLoads value into the encoding/json shapes
// (map[string]any for an object, the last of duplicate keys winning as in a
// Python dict), for the readers written against those.
func jsonPlain(v any) any {
	switch x := v.(type) {
	case pyx.JsonObj:
		m := make(map[string]any, len(x))
		for _, kv := range x {
			m[kv.K] = jsonPlain(kv.V)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonPlain(e)
		}
		return out
	}
	return v
}

func DmIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func DmIsLink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}
