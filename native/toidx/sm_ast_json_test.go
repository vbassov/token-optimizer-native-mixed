package main

// sm_ast_json_test.go: loads the JSON tree native/tests/sm_ast_dump.py writes
// (the oracle: CPython's own ast.parse) into smNode values, and runs the oracle.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// smOracleDump is one document of sm_ast_dump.py.
type smOracleDump struct {
	OK    bool
	Error string
	Tree  *smNode
	Src   map[*smNode]string // ast.unparse of the node (with --src)
	SrcEr map[*smNode]string // the exception class when ast.unparse raised
}

// smOraclePython is the interpreter of the oracle: SM_ORACLE_PYTHON, else "python".
func smOraclePython() string {
	if py := os.Getenv("SM_ORACLE_PYTHON"); py != "" {
		return py
	}
	return "python"
}

// smOracleRun runs `python sm_ast_dump.py file [--src]`; the test is skipped
// when the interpreter is not there.
func smOracleRun(t testing.TB, file string, withSrc bool) *smOracleDump {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "tests", "sm_ast_dump.py"))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-I", script, file}
	if withSrc {
		args = append(args, "--src")
	}
	cmd := exec.Command(smOraclePython(), args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Skipf("oracle python unavailable or failed: %v %s", err, stderr.String())
	}
	d, err := smLoadOracle(out.Bytes())
	if err != nil {
		t.Fatalf("oracle output of %s: %v", file, err)
	}
	return d
}

func smLoadOracle(data []byte) (*smOracleDump, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := smOrdered(dec)
	if err != nil {
		return nil, err
	}
	top, ok := v.(*smObj)
	if !ok {
		return nil, errors.New("oracle output is not an object")
	}
	d := &smOracleDump{Src: map[*smNode]string{}, SrcEr: map[*smNode]string{}}
	d.OK, _ = top.get("ok").(bool)
	d.Error, _ = top.get("error").(string)
	if d.OK {
		n, err := smFromJSON(top.get("tree"), d)
		if err != nil {
			return nil, err
		}
		d.Tree = n
	}
	return d, nil
}

// smObj is a JSON object that keeps its key order.
type smObj struct {
	keys []string
	vals map[string]any
}

func (o *smObj) get(k string) any { return o.vals[k] }

// smOrdered decodes one JSON value; objects keep their key order.
func smOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := &smObj{vals: map[string]any{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key := kt.(string)
				val, err := smOrdered(dec)
				if err != nil {
					return nil, err
				}
				o.keys = append(o.keys, key)
				o.vals[key] = val
			}
			if _, err := dec.Token(); err != nil && err != io.EOF {
				return nil, err
			}
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				val, err := smOrdered(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, val)
			}
			if _, err := dec.Token(); err != nil && err != io.EOF {
				return nil, err
			}
			return list, nil
		}
	}
	return tok, nil
}

func smFromJSON(v any, d *smOracleDump) (*smNode, error) {
	m, ok := v.(*smObj)
	if !ok {
		return nil, errors.New("node is not an object")
	}
	kind, _ := m.get("_").(string)
	n := &smNode{Kind: kind}
	num := func(key string) int {
		if x, ok := m.get(key).(json.Number); ok {
			i, _ := x.Int64()
			return int(i)
		}
		return 0
	}
	n.Lineno, n.EndLineno, n.Col, n.EndCol = num("lineno"), num("end_lineno"), num("col"), num("end_col")
	if s, ok := m.get("src").(string); ok {
		d.Src[n] = s
	}
	if s, ok := m.get("src_error").(string); ok {
		d.SrcEr[n] = s
	}
	for _, key := range m.keys {
		switch key {
		case "_", "lineno", "end_lineno", "col", "end_col", "src", "src_error":
			continue
		}
		f := smField{Name: key}
		switch x := m.get(key).(type) {
		case nil:
		case string:
			f.Val = x
		case bool:
			f.Val = x
		case json.Number:
			i, err := x.Int64()
			if err != nil {
				return nil, err
			}
			f.Val = i
		case []any:
			f.IsList = true
			for _, it := range x {
				switch y := it.(type) {
				case nil:
					f.List = append(f.List, nil)
				case *smObj:
					c, err := smFromJSON(y, d)
					if err != nil {
						return nil, err
					}
					f.List = append(f.List, c)
				case string:
					// a list of plain strings (Global.names, Nonlocal.names): kept as a node-less value list
					f.Val = appendStrList(f.Val, y)
				default:
					return nil, errors.New("list item of unexpected type in " + kind + "." + key)
				}
			}
		case *smObj:
			if _, isNode := x.vals["_"]; isNode {
				c, err := smFromJSON(x, d)
				if err != nil {
					return nil, err
				}
				f.Node = c
			} else {
				c, err := smConstFromJSON(x)
				if err != nil {
					return nil, err
				}
				f.Val = c
			}
		}
		n.F = append(n.F, f)
	}
	return n, nil
}

func appendStrList(cur any, s string) any {
	list, _ := cur.([]string)
	return append(list, s)
}

func smConstFromJSON(m *smObj) (smConst, error) {
	t, _ := m.get("t").(string)
	c := smConst{T: t}
	switch t {
	case "str":
		c.S, _ = m.get("v").(string)
	case "bytes":
		h, _ := m.get("v").(string)
		b, err := hex.DecodeString(h)
		if err != nil {
			return c, err
		}
		c.B = b
	case "int":
		s, _ := m.get("v").(string)
		i, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return c, errors.New("bad int " + s)
		}
		c.I = i
	case "float", "complex":
		h, _ := m.get("h").(string) // float.hex(): exact; Go's ParseFloat reads it (and inf, nan)
		f, err := strconv.ParseFloat(h, 64)
		if err != nil {
			return c, err
		}
		c.F = f
	case "bool":
		c.V, _ = m.get("v").(bool)
	}
	return c, nil
}
