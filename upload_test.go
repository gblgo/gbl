// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

func TestUploadCapAndSpill(t *testing.T) {
	for _, n := range []int{80 << 10, 160 << 10} {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, err := w.CreateFormFile("file", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/", &buf)
		err = parseMultipartBody(req, w.Boundary(), 128<<10, 8<<10)
		if n > 128<<10 {
			if !errors.Is(err, errRequestBodyTooLarge) {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupMultipart(req)
		if req.MultipartForm.File["file"][0].Size != int64(n) {
			t.Fatal("size changed")
		}
	}
}
