// Package migrations holds the SQL migrations, built into the server binary.
package migrations

import "embed"

// Files contains the migrations.
//
//go:embed *.sql
var Files embed.FS
