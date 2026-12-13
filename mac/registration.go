// Package mac shares Atelier.app's bundled contract with the cross-platform CLI.
package mac

import _ "embed"

//go:embed Sources/AtelierKit/Provider/provider-register.json
var Registration string
