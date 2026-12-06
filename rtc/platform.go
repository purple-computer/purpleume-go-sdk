package rtc

import "runtime"

// platform is reported to the server for diagnostics.
var platform = runtime.GOOS + "/" + runtime.GOARCH
