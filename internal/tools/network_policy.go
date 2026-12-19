package tools

import (
	"net/http"
	"time"

	"ageage/internal/netpolicy"
)

type NetworkPolicy = netpolicy.NetworkPolicy

var publicNetwork NetworkPolicy

func NewNetworkPolicy(allowed, blocked []string) *NetworkPolicy {
	return netpolicy.NewNetworkPolicy(allowed, blocked)
}

func NewHTTPClient(timeout time.Duration) *http.Client {
	return netpolicy.NewHTTPClient(timeout)
}
