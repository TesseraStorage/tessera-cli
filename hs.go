package main

import (
	client "go.sia.tech/indexd/client/v2"
	siastorage "go.sia.tech/siastorage"
)

func hs() []siastorage.Option {
	return []siastorage.Option{siastorage.WithHostClient(func(hc siastorage.HostClient) siastorage.HostClient {
		if c, ok := hc.(*client.Client); ok {
			p := c.Provider()
			p.Q1, p.Q2 = true, true
		}
		return hc
	})}
}
