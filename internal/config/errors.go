package config

import "errors"

// ErrSharedPort is a listener whose port another listener already uses.
var ErrSharedPort = errors.New("port shared with another listener")
