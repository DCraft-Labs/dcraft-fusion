// Package localtest lets the tests of a package reach services on this computer, as an operator could allow it.
// Import it for its effect.
package localtest

import "os"

func init() { _ = os.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1,::1,localhost") }
