package main

// fsx_json.go: the one JSON file reader. Every reader of a JSON file
// (settings, config, ledgers, price tables, plugin registries) takes the same
// steps: stat, size cap, read, optional UTF-8 BOM, UTF-8 check, jsonLoads
// (json.loads rules). What differs per caller is what it does with each
// outcome, so readJSONFile reports the outcome and leaves that to the caller.

import (
	"bytes"
	"errors"
	"os"
	"unicode/utf8"
)

// The outcome of readJSONFile.
const (
	jsonFileMissing    = iota // stat fails (Path.exists() False)
	jsonFileNotRegular        // exists, not a regular file
	jsonFileReadError         // open/read raised OSError (err holds it)
	jsonFileBadUTF8           // UnicodeDecodeError (a ValueError)
	jsonFileBadJSON           // json.JSONDecodeError (a ValueError), a BOM without stripBOM included
	jsonFileOK
	jsonFileTooBig // larger than maxBytes; nothing was read
	jsonFileUnsure // jsonLoads cannot judge the text (errPyJSONUnsure)
)

type jsonFile struct {
	state int
	v     any   // jsonLoads value when state == jsonFileOK
	err   error // the read error when state == jsonFileReadError
}

// jsonFileMax is the cap of the quality and settings readers (ptQReadJSON).
const jsonFileMax = 8 << 20

type jsonFileOpts struct {
	maxBytes int64 // 0: no cap
	stripBOM bool  // encoding="utf-8-sig": a leading BOM is dropped
	shared   bool  // read through readFileShared (never blocks a writer's replace)
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// readJSONFile reads and decodes the JSON file at path. Text mode's newline
// translation is not applied: it cannot change what json.loads accepts (raw
// CR/LF are whitespace or invalid control characters either way).
func readJSONFile(path string, o jsonFileOpts) jsonFile {
	st, err := os.Stat(path)
	if err != nil {
		return jsonFile{state: jsonFileMissing}
	}
	if !st.Mode().IsRegular() {
		return jsonFile{state: jsonFileNotRegular}
	}
	if o.maxBytes > 0 && st.Size() > o.maxBytes {
		return jsonFile{state: jsonFileTooBig}
	}
	var data []byte
	if o.shared {
		data, err = readFileShared(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return jsonFile{state: jsonFileReadError, err: err}
	}
	if o.maxBytes > 0 && int64(len(data)) > o.maxBytes {
		return jsonFile{state: jsonFileTooBig} // grew between the stat and the read
	}
	if bytes.HasPrefix(data, utf8BOM) {
		if !o.stripBOM {
			return jsonFile{state: jsonFileBadJSON} // json.loads: "Unexpected UTF-8 BOM"
		}
		data = data[len(utf8BOM):]
	}
	if !utf8.Valid(data) {
		return jsonFile{state: jsonFileBadUTF8}
	}
	v, err := jsonLoads(string(data))
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return jsonFile{state: jsonFileBadJSON}
		}
		return jsonFile{state: jsonFileUnsure}
	}
	return jsonFile{state: jsonFileOK, v: v}
}

// jsonPlain turns a jsonLoads value into the encoding/json shapes
// (map[string]any for an object, the last of duplicate keys winning as in a
// Python dict), for the readers written against those.
func jsonPlain(v any) any {
	switch x := v.(type) {
	case jsonObj:
		m := make(map[string]any, len(x))
		for _, kv := range x {
			m[kv.k] = jsonPlain(kv.v)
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
