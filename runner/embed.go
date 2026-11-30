// Package runner holds the runner image's build files. They are embedded in the controller so it can
// rebuild the image itself when a new actions/runner release comes out.
package runner

import "embed"

// Files contains Containerfile and entrypoint.sh, at the paths the Containerfile expects relative to
// the build context root ("runner/...").
//
//go:embed Containerfile entrypoint.sh
var Files embed.FS
