// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"strings"
	"testing"
)

func TestAdapterImportHints(t *testing.T) {
	for name, path := range map[string]string{
		"cloud.client":             "cloud/client",
		"cloud.nacos.config":       "cloud-alibaba/nacos",
		"cloud.nacos.discovery":    "cloud-alibaba/nacos",
		"cloud.sentinel":           "cloud-alibaba/sentinel",
		"cloud.seata":              "cloud-alibaba/seata",
		"logging":                  "contrib/logging/zap",
		"datasource":               "contrib/database",
		"orm.gorm":                 "contrib/orm/gorm",
		"mq.rocketmq":              "contrib/mq/rocketmq",
		"cache.redis":              "contrib/cache/redis",
		"security.casbin":          "contrib/security/casbin",
		"security.jwt":             "contrib/security/jwt",
		"storage.minio":            "contrib/storage/minio",
		"storage.oss":              "contrib/storage/oss",
		"observability.otel":       "contrib/observability/otel",
		"observability.prometheus": "contrib/observability/prometheus",
		"swagger":                  "contrib/swagger",
	} {
		if got := importHint(name); !strings.Contains(got, "github.com/gblgo/"+path+")") {
			t.Errorf("%s: expected %s, got %q", name, path, got)
		}
	}
	if got := importHint("private.adapter"); got != "" {
		t.Fatal("unexpected path for private adapter", got)
	}
}
