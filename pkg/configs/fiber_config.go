package configs

import (
	"os"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
)

// FiberConfig func for configuration Fiber app.
// See: https://docs.gofiber.io/api/fiber#config
func FiberConfig() fiber.Config {
	// Define server settings.
	readTimeoutSecondsCount, _ := strconv.Atoi(os.Getenv("SERVER_READ_TIMEOUT"))

	// Return Fiber configuration.
	return fiber.Config{
		ReadTimeout: time.Second * time.Duration(readTimeoutSecondsCount),
		// Default is 4 MiB; bumped so backup upload (full data dir, can be
		// hundreds of MB) and other large multipart uploads succeed. Stays
		// safely under int32 max so 32-bit ARM builds don't overflow.
		BodyLimit: 1024 * 1024 * 1024, // 1 GiB
		// Bodies are streamed, not read up front: with a 1 GiB limit, reading
		// before any check let an anonymous client make the server allocate
		// up to 1 GiB per connection. middleware.BodySizeGuard keeps every
		// route but the uploads at 16 MiB before a body is read.
		StreamRequestBody: true,
	}
}
