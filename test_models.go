/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

package mcp

type testInput struct {
	Name string `json:"name" mcp:"description=person name"`
}

type testOutput struct {
	Greeting string `json:"greeting"`
}

type recursiveInput struct {
	Next *recursiveInput `json:"next,omitempty"`
}
