//go:build !linux && !windows

package main

import (
	"context"
	"errors"
)

// BOB builds minions for Linux and Windows only.
var errNotThisOS = errors.New("not on this OS")

func hostRoutes() ([]route, error) { return nil, errNotThisOS }

func hostNeighbors() ([]neighbor, error) { return nil, errNotThisOS }

func hostLogons() ([]logon, error) { return nil, errNotThisOS }

func hostSoftware(context.Context) ([]pkg, error) { return nil, errNotThisOS }
