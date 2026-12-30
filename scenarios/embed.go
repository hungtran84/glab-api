package scenarios

import "embed"

// FS embeds scenario metadata and instructions.
//
//go:embed k8s-crashloop-debug/*
var FS embed.FS
