// Package transition scopes strict response checks to the closed startup.
package transition

import "context"

type Read struct {
	context.Context
	Channel, Root string
}
