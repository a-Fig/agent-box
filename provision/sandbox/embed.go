// Package sandbox embeds the script that makes a rented sandbox's image into a box, so box can
// build that image without a checkout of this repository.
package sandbox

import _ "embed"

// Toolchain is run as root on Ubuntu 24.04 while the image builds.
//
//go:embed toolchain.sh
var Toolchain string
