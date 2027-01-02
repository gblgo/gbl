// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package sdklog

import (
	"strings"
	"testing"
)

func TestSDKMessageRedaction(t *testing.T) {
	for _, text := range []string{"postgresql://db:private@localhost/db", "open db:private@tcp(localhost:3306)/db", "password = private", "Password=private", "actionContext=private", "setting params to stmt: private"} {
		if got := Logger("seata").message(text); strings.Contains(got, "private") {
			t.Errorf("failed to redact %q", text)
		}
	}
	if got := Logger("gorm").message("replica ", "unavailable"); got != "replica unavailable" {
		t.Fatal(got)
	}
}
