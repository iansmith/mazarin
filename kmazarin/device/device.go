package device

import "mazzy/kmazarin/deviceapi"

// Re-export interfaces from deviceapi for convenience
type Discoverable = deviceapi.Discoverable
type Closable = deviceapi.Closable
type ByteStream = deviceapi.ByteStream
type BlockDevice = deviceapi.BlockDevice
type Clock = deviceapi.Clock
type InterruptController = deviceapi.InterruptController
type InterruptUser = deviceapi.InterruptUser
