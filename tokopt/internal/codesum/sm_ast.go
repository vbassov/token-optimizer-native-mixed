package codesum

// sm_ast.go: the Python syntax tree the structure map needs, in the shape of
// CPython's `ast` module. Every node mirrors an `ast` class: Kind is the class
// name, F holds the fields in the class's `_fields` order (the `ctx` field of
// Name/Attribute/Subscript/Starred/List/Tuple is left out: it is a constant per
// position and nothing in the port reads it).
//
// Producers: SmParsePython (sm_pyparse*.go: the equivalent of ast.parse) and the
// oracle loader in sm_ast_json_test.go. Consumers: smUnparse (sm_unparse*.go:
// ast.unparse), the outline builder (sm_python.go) and the code-map indexer
// (cm_index.go).

import (
	"math/big"
)

// smConst is the payload of ast.Constant.value.
type smConst struct {
	T string // "str", "bytes", "int", "float", "complex", "bool", "None", "Ellipsis"
	S string // str value
	B []byte // bytes value
	I *big.Int
	F float64 // float value; for complex the IMAGINARY part (the real part is always 0 in source)
	V bool    // bool value
}

// smField is one entry of a node's _fields. Exactly one of Node / List / Val is
// meaningful: IsList marks a list field (List may be empty, elements may be
// nil for None entries such as Dict.keys or arguments.kw_defaults); otherwise
// Node is a child (nil = None) unless Val is set.
//
// Val holds a scalar: nil (None), string (identifiers, operator-free text),
// int64, bool or smConst (Constant.value only). A list of plain strings
// (Global.names, Nonlocal.names, MatchClass.kwd_attrs) has IsList true and the
// strings in Val as a []string (List stays nil).
type smField struct {
	Name   string
	Node   *SmNode
	List   []*SmNode
	Val    any
	IsList bool
}

// SmNode is one ast node.
type SmNode struct {
	Kind      string
	Lineno    int // 1-based; 0 for nodes that have no position (arguments, comprehension, withitem, ...)
	EndLineno int
	Col       int // col_offset (UTF-8 bytes, as CPython reports it)
	EndCol    int
	F         []smField
}

// smOperatorKinds are the ast operator classes: leaf nodes that carry no data
// beyond their class name (Add, Sub, And, Not, Eq, ...).
var smOperatorKinds = map[string]bool{
	"And": true, "Or": true,
	"Add": true, "Sub": true, "Mult": true, "MatMult": true, "Div": true, "Mod": true, "Pow": true,
	"LShift": true, "RShift": true, "BitOr": true, "BitXor": true, "BitAnd": true, "FloorDiv": true,
	"Invert": true, "Not": true, "UAdd": true, "USub": true,
	"Eq": true, "NotEq": true, "Lt": true, "LtE": true, "Gt": true, "GtE": true,
	"Is": true, "IsNot": true, "In": true, "NotIn": true,
}

// field returns the named field (nil when the class has none).
func (n *SmNode) field(name string) *smField {
	for i := range n.F {
		if n.F[i].Name == name {
			return &n.F[i]
		}
	}
	return nil
}

// node is the child node of a field (nil for None or a missing field).
func (n *SmNode) Node(name string) *SmNode {
	if f := n.field(name); f != nil {
		return f.Node
	}
	return nil
}

// list is the node list of a field (nil for a missing field).
func (n *SmNode) List(name string) []*SmNode {
	if f := n.field(name); f != nil {
		return f.List
	}
	return nil
}

// str is the string scalar of a field ("" for None or a missing field).
func (n *SmNode) Str(name string) string {
	if f := n.field(name); f != nil {
		if s, ok := f.Val.(string); ok {
			return s
		}
	}
	return ""
}

// isNoneStr reports whether a string field is present and None.
func (n *SmNode) isNoneStr(name string) bool {
	f := n.field(name)
	return f != nil && f.Val == nil && f.Node == nil && !f.IsList
}

// integer is the int scalar of a field (0 for None or a missing field).
func (n *SmNode) Integer(name string) int64 {
	if f := n.field(name); f != nil {
		if v, ok := f.Val.(int64); ok {
			return v
		}
	}
	return 0
}

// constVal is Constant.value.
func (n *SmNode) constVal() (smConst, bool) {
	if f := n.field("value"); f != nil {
		c, ok := f.Val.(smConst)
		return c, ok
	}
	return smConst{}, false
}

// SmChildren is ast.iter_child_nodes (operators omitted: they are leaves that no
// consumer inspects), fields in order, list items in order, None skipped.
func SmChildren(n *SmNode) []*SmNode {
	var out []*SmNode
	for i := range n.F {
		f := &n.F[i]
		if f.IsList {
			for _, c := range f.List {
				if c != nil && !smOperatorKinds[c.Kind] {
					out = append(out, c)
				}
			}
		} else if f.Node != nil && !smOperatorKinds[f.Node.Kind] {
			out = append(out, f.Node)
		}
	}
	return out
}

// SmWalk is ast.walk: breadth-first through a deque, popleft then extend with the
// children (the order ast.walk yields).
func SmWalk(root *SmNode, visit func(*SmNode)) {
	queue := []*SmNode{root}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		queue = append(queue, SmChildren(n)...)
		visit(n)
	}
}

// smDocstring is ast.get_docstring(node, clean=False) for Module, ClassDef,
// FunctionDef and AsyncFunctionDef: the value of a leading string-constant
// expression statement.
func smDocstring(n *SmNode) (string, bool) {
	body := n.List("body")
	if len(body) == 0 {
		return "", false
	}
	first := body[0]
	if first.Kind != "Expr" {
		return "", false
	}
	v := first.Node("value")
	if v == nil || v.Kind != "Constant" {
		return "", false
	}
	c, ok := v.constVal()
	if !ok || c.T != "str" {
		return "", false
	}
	return c.S, true
}
