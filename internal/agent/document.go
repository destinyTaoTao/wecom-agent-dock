package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"io/fs"
	"os"
)

// Extract only main-body text. Do not unpack filenames, render Office
// objects, invoke a converter, or follow relationships or external URLs.
func readWordText(ctx context.Context, root *os.Root, rel string) ([]byte, error) {
	if st, err := root.Lstat(rel); err != nil || !st.Mode().IsRegular() || st.Size() > 20<<20 {
		return nil, fs.ErrInvalid
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 20<<20 {
		return nil, fs.ErrInvalid
	}
	z, err := zip.NewReader(f, st.Size())
	if err != nil || len(z.File) > 4096 {
		return nil, fs.ErrInvalid
	}
	var main *zip.File
	for _, entry := range z.File {
		if entry.Name == "word/document.xml" {
			if main != nil || entry.UncompressedSize64 > maxReadBytes || !entry.Mode().IsRegular() {
				return nil, fs.ErrInvalid
			}
			main = entry
		}
	}
	if main == nil {
		return nil, fs.ErrInvalid
	}
	r, err := main.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	input := &io.LimitedReader{R: r, N: maxReadBytes + 1}
	dec := xml.NewDecoder(input)
	var out bytes.Buffer
	var depth int
	var inText bool
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil || input.N <= 0 || out.Len() > maxReadBytes {
			return nil, fs.ErrInvalid
		}
		switch el := token.(type) {
		case xml.StartElement:
			depth++
			if depth > 128 {
				return nil, fs.ErrInvalid
			}
			switch el.Name.Local {
			case "t":
				inText = true
			case "br", "cr":
				out.WriteByte('\n')
			case "tab":
				out.WriteByte('\t')
			}
		case xml.EndElement:
			depth--
			switch el.Name.Local {
			case "t":
				inText = false
			case "p":
				out.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				out.Write(el)
			}
		case xml.Directive:
			return nil, fs.ErrInvalid
		}
	}
	if out.Len() == 0 || input.N <= 0 || out.Len() > maxReadBytes {
		return nil, fs.ErrInvalid
	}
	return out.Bytes(), nil
}
