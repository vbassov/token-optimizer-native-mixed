package keepwarm

import (
	"bufio"
	"io"
)

// ColTSEachLine yields every "\n"-terminated line of r (the last one may lack
// it), with no length limit: _indexed_lines yields every record.
func ColTSEachLine(r io.Reader, yield func(line []byte)) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			big := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = br.ReadSlice('\n')
				big = append(big, line...)
			}
			line = big
		}
		if len(line) > 0 {
			yield(line)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
