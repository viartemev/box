// Package catalog embeds the built-in catalog: the roles box setup offers, the
// services they choose from and the part common to all of them. A company
// replaces and extends it as data — box catalog source <URL>, see catalogdir.go.
package catalog

import "embed"

//go:embed company.yaml services roles
var FS embed.FS
