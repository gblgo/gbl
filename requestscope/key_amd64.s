// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build gc && !purego

#include "textflag.h"

TEXT ·currentKey(SB), NOSPLIT, $0-8
	MOVQ TLS, CX
	MOVQ 0(CX)(TLS*1), DX
	MOVQ DX, ret+0(FP)
	RET
