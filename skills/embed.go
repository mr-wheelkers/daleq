// Package skills carries the daleq skill inside the binary, so `daleq init --no-plugin` can copy it into a project.
package skills

import _ "embed"

// Daleq is skills/daleq/SKILL.md.
//
//go:embed daleq/SKILL.md
var Daleq string
