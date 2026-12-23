package config

import "bytes"

func newStrictReader(data []byte) *bytes.Reader { return bytes.NewReader(data) }
