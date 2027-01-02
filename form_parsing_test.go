// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestFormSelectedAndNativeViews(t *testing.T) {
	keys := requestKeySet{"id": {}, "tag": {}, "extra": {}}
	for _, repeat := range []int{1, 31, 800} {
		body := "id=A+B&tag=a%2Bb&" + strings.Repeat("tag=west&", repeat) + "%74ag=%E5%8C%97&ignored=one"
		r := httptest.NewRequest("POST", "/test?extra=query&id=no&tag=no&other=1", strings.NewReader(body))
		r.Header.Set("Content-Type", xWwwFormUrlencoded)
		selected, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, keys)
		if err != nil {
			t.Fatal(err)
		}
		want, err := url.ParseQuery(body)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, r.PostForm) {
			t.Errorf("postForm differs for %d", repeat)
		}
		merged := cloneFormValues(want)
		for k, v := range r.URL.Query() {
			merged[k] = append(merged[k], v...)
		}
		if !reflect.DeepEqual(merged, r.Form) {
			t.Errorf("merged form differs for %d", repeat)
		}
		delete(want, "ignored")
		want.Set("extra", "query")
		if !reflect.DeepEqual(want, selected.urlValues()) {
			t.Errorf("selection differs for %d", repeat)
		}
		selected.values["tag"][0] = "changed"
		releasePooledForm(selected)
		if r.PostForm.Get("tag") != "a+b" || r.Form.Get("tag") != "a+b" {
			t.Fatalf("shared backing data for %d", repeat)
		}
	}
}

func TestFormSyntaxAndPrecedence(t *testing.T) {
	for _, text := range []string{"tag=ok&other=bad%", "tag=ok&ignored=bad;bad", strings.Repeat("tag=ok&", 800) + "unknown=%xx", strings.Repeat("k=v&", maxQueryParameters) + "extra=1"} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(text))
		r.Header.Set("Content-Type", xWwwFormUrlencoded)
		if form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, requestKeySet{"tag": {}}); err == nil || form != nil {
			t.Errorf("invalid form accepted, length=%d", len(text))
		}
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader("a=1&a=2&other=ok"))
	r.Header.Set("Content-Type", xWwwFormUrlencoded)
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, requestKeySet{"a": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer releasePooledForm(form)
	c := Context{form: form, request: r}
	if c.FormValue("a") != "1" || c.PostFormValue("other") != "ok" {
		t.Fatal(form.values)
	}
}

func TestLargeFormMatchesNetURL(t *testing.T) {
	for _, text := range []string{"a&b=&x=%26&n=%2B&language=中文", strings.Repeat("hello=a+b&%68ello=a%20b&", 300), strings.Repeat("a&b&c&d&e&f&g&h&i&j&k&l&m&n&o&p&q&r&s&t&u&v&", 5)} {
		f := acquirePooledForm(1)
		f.bodyBuffer.WriteString(text)
		got, n, err := f.parseNativeAndSelected(nil, false)
		releasePooledForm(f)
		want, parseErr := url.ParseQuery(text)
		total := 0
		for _, v := range want {
			total += len(v)
		}
		if parseErr != nil || err != nil || n != total || !reflect.DeepEqual(got, want) {
			t.Fatalf("len=%d count=%d want=%d parse=%v err=%v", len(text), n, total, parseErr, err)
		}
	}
}
