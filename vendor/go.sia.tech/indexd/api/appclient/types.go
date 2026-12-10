package appclient

import (
	"errors"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/api"
	"go.sia.tech/indexd/hosts"
)

const (
	ApplicationJSON        = "application/json"
	ApplicationOctetStream = "application/octet-stream"

	QueryParamCredential = "sc"
	QueryParamSignature  = "ss"
	QueryParamValidUntil = "sv"
)

type (
	Info struct {
		AppID       types.Hash256 `json:"appID"`
		Name        string        `json:"name"`
		Description string        `json:"description"`
		LogoURL     string        `json:"logoURL"`
		ServiceURL  string        `json:"serviceURL"`
		CallbackURL string        `json:"callbackURL"`
	}

	RegisterAppRequest struct {
		Info

		PreAuthorizedKey          types.PublicKey `json:"preAuthorizedKey,omitzero"`
		PreAuthorizationSignature types.Signature `json:"preAuthorizationSignature,omitzero"`
	}

	AuthConnectStatusResponse struct {
		Approved bool `json:"approved"`

		Reconnecting bool          `json:"reconnecting"`
		UserSecret   types.Hash256 `json:"userSecret,omitzero"`
	}

	RegisterAppResponse struct {
		ResponseURL string    `json:"responseURL"`
		StatusURL   string    `json:"statusURL"`
		RegisterURL string    `json:"registerURL"`
		Expiration  time.Time `json:"expiration"`
	}

	AccountResponse struct {
		AccountKey       proto.Account `json:"accountKey"`
		MaxPinnedData    uint64        `json:"maxPinnedData"`
		RemainingStorage uint64        `json:"remainingStorage"`
		Ready            bool          `json:"ready"`
		PinnedData       uint64        `json:"pinnedData"`
		PinnedSize       uint64        `json:"pinnedSize"`
		App              api.AppMeta   `json:"app"`
		LastUsed         time.Time     `json:"lastUsed"`
	}

	RegisterAppKeyRequest struct {
		AppKey types.PublicKey `json:"appKey"`

		Signature types.Signature `json:"signature"`
	}

	ApproveAppRequest struct {
		Approve bool `json:"approve"`
	}

	SharedHost struct {
		hosts.HostInfo
		Token proto.AccountToken `json:"token"`
	}
)

var ErrUserRejected = errors.New("user rejected connection request")

func RequestHash(method string, hostname, path string, validUntil time.Time, body []byte) types.Hash256 {
	h := types.NewHasher()
	h.E.Write([]byte(method))
	h.E.Write([]byte(hostname))
	h.E.Write([]byte(path))
	h.E.WriteUint64(uint64(validUntil.Unix()))
	if body != nil {
		h.E.Write(body)
	}
	return h.Sum()
}

func PreAuthorizationHash(ephemeralKey types.PublicKey, request RegisterAppRequest) types.Hash256 {
	h := types.NewHasher()
	h.E.WriteString("indexd/preauthorize-app/v1")
	ephemeralKey.EncodeTo(h.E)
	request.AppID.EncodeTo(h.E)
	h.E.WriteString(request.Name)
	h.E.WriteString(request.Description)
	h.E.WriteString(request.LogoURL)
	h.E.WriteString(request.ServiceURL)
	h.E.WriteString(request.CallbackURL)
	request.PreAuthorizedKey.EncodeTo(h.E)
	return h.Sum()
}

func RegisterAppKeyHash(ephemeralKey types.PublicKey, requestID string) types.Hash256 {
	h := types.NewHasher()
	h.E.Write([]byte("registerAppKey"))
	h.E.Write(ephemeralKey[:])
	h.E.Write([]byte(requestID))
	return h.Sum()
}
