package api

import "go.sia.tech/core/types"

type AppMeta struct {
	ID          types.Hash256 `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	LogoURL     string        `json:"logoURL"`
	ServiceURL  string        `json:"serviceURL"`
}
