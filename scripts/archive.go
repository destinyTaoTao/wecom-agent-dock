package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func archive(path, src string, files []string) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	closeBeforeReturn := func(c io.Closer) {
		if e := c.Close(); err == nil {
			err = e
		}
	}
	defer closeBeforeReturn(f)
	var put func(name string, mode fs.FileMode, data []byte) error
	if strings.HasSuffix(path, ".zip") {
		z := zip.NewWriter(f)
		defer closeBeforeReturn(z)
		put = func(name string, mode fs.FileMode, data []byte) error {
			h := &zip.FileHeader{Name: name, Method: zip.Deflate}
			h.Modified = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
			h.SetMode(mode)
			w, e := z.CreateHeader(h)
			if e != nil {
				return e
			}
			_, e = w.Write(data)
			return e
		}
	} else {
		g := gzip.NewWriter(f)
		defer closeBeforeReturn(g)
		t := tar.NewWriter(g)
		defer closeBeforeReturn(t)
		put = func(name string, mode fs.FileMode, data []byte) error {
			if e := t.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: int64(mode), Size: int64(len(data))}); e != nil {
				return e
			}
			_, e := t.Write(data)
			return e
		}
	}
	slices.Sort(files)
	for _, rel := range files {
		raw, e := os.ReadFile(filepath.Join(src, rel))
		if e != nil {
			return e
		}
		mode := fs.FileMode(0644)
		if rel == "wecom-agent-dock" || strings.HasSuffix(rel, ".command") || strings.HasSuffix(rel, ".sh") {
			mode = 0755
		}
		if err = put(project+"/"+rel, mode, raw); err != nil {
			return err
		}
	}
	return nil
}
