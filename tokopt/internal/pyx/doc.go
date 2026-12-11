// Package pyx is the kernel of the port: Python semantics in Go. It holds
// Python values and truthiness, json.loads / json.dumps with Python's rules
// (order-keeping objects, surrogate handling), str methods, the re module
// over regexp2, shlex and the tomllib subset. It imports nothing of the
// module; everything else may import it.
package pyx
