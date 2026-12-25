package position

import (
	"context"
	"time"

	"github.com/acoinfo/vsoa/internal/positionlookup"
)

type LookUpRequest struct {
	Name string `json:"name"`
}

var (
	ErrLookUpTimeOut  = positionlookup.ErrTimeout
	ErrServerNotFound = positionlookup.ErrNotFound
)

func (p *Position) LookUp(name string, address string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return positionlookup.Lookup(ctx, address, LookUpRequest{Name: name}, p)
}
