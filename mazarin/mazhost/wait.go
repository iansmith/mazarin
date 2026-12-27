//go:build mazhost

package mazhost

import (
	"fmt"

	"mazzy/mazarin/sys"
)

// WaitForShepherdReady polls until the named shepherd has called SetReady(true),
// or returns an error if maxWaitSeconds expires. See sys.WaitForShepherdReady
// for error semantics.
func WaitForShepherdReady(name string, maxWaitSeconds int) error {
	return sys.WaitForShepherdReady(name, maxWaitSeconds)
}

// WaitForCoreServices waits for fs, rachel, and linux to all signal Ready.
// See sys.WaitForCoreServices for the rationale.
func WaitForCoreServices(maxWaitSeconds int) error {
	return sys.WaitForCoreServices(maxWaitSeconds)
}

// EnterScratchDir is how an ordinary shepherd starts its file I/O: it waits for
// the core services, calls waitMore (the shepherd's wait for anything else it
// needs, or nil), then makes its scratch directory and moves into it. It panics,
// naming who, if the core services or the directory fail.
func EnterScratchDir(who string, waitMore func()) string {
	if err := sys.WaitForCoreServices(sys.DependencyWaitSeconds); err != nil {
		panic(fmt.Sprintf("[%s] FATAL: core services: %v", who, err))
	}
	if waitMore != nil {
		waitMore()
	}
	scratch, err := sys.SetupScratchDir(true)
	if err != nil {
		panic(fmt.Sprintf("[%s] FATAL: scratchdir: %v", who, err))
	}
	fmt.Printf("[%s] scratch dir: %s\n", who, scratch)
	return scratch
}
