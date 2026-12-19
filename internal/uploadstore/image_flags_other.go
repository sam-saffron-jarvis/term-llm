//go:build !unix

package uploadstore

import "os"

const imageReadFlags = os.O_RDONLY
