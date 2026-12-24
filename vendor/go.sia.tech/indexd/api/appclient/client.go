package appclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/api"
	"go.sia.tech/indexd/hosts"
	"go.sia.tech/indexd/sharing"
	"go.sia.tech/indexd/slabs"
)

const (
	defaultValidity = 10 * time.Minute
)

type Client struct {
	baseURL string

	validity time.Duration
}

type requestAppConnectionOptions struct {
	preAuthorizedKey types.PrivateKey
}

type RequestAppConnectionOption func(*requestAppConnectionOptions)

func WithPreAuthorizedKey(key types.PrivateKey) RequestAppConnectionOption {
	return func(opts *requestAppConnectionOptions) {
		opts.preAuthorizedKey = key
	}
}

type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	msg := e.Body
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if msg == "" {
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, msg)
}

func Sign(appKey types.PrivateKey, validUntil time.Time, method, endpointURL string, requestBuf []byte) (*url.URL, io.Reader, error) {
	u, err := url.Parse(endpointURL)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse URL: %w", err)
	}

	sigHash := RequestHash(method, u.Host, u.Path, validUntil, requestBuf)

	val := url.Values{}
	val.Set(QueryParamValidUntil, fmt.Sprint(validUntil.Unix()))

	pk := appKey.PublicKey()
	val.Set(QueryParamCredential, base64.URLEncoding.EncodeToString(pk[:]))

	sig := appKey.SignHash(sigHash)
	val.Set(QueryParamSignature, base64.URLEncoding.EncodeToString(sig[:]))

	q := u.Query()
	for k, v := range val {
		for _, s := range v {
			q.Add(k, s)
		}
	}
	u.RawQuery = q.Encode()
	var body io.Reader = http.NoBody
	if requestBuf != nil {
		body = bytes.NewReader(requestBuf)
	}
	return u, body, nil
}

func DoRequest(ctx context.Context, method string, u *url.URL, body io.Reader, accept string) (io.ReadCloser, error) {
	if u == nil {
		return nil, errors.New("nil URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", accept)

	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	if !(200 <= r.StatusCode && r.StatusCode < 300) {
		defer r.Body.Close()
		defer io.Copy(io.Discard, r.Body)
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1024))
		return nil, &HTTPError{StatusCode: r.StatusCode, Body: strings.TrimSpace(string(b))}
	} else if contentType := r.Header.Get("Content-Type"); r.StatusCode != http.StatusNoContent && accept != contentType {
		defer r.Body.Close()
		defer io.Copy(io.Discard, r.Body)
		return nil, fmt.Errorf("expected content type %s, got %s", accept, contentType)
	}

	return r.Body, nil
}

func (c *Client) signedRequestCustom(ctx context.Context, appKey types.PrivateKey, accept, method, route string, request any) (io.ReadCloser, error) {
	var requestBuf []byte
	if request != nil {
		var err error
		requestBuf, err = json.Marshal(request)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request data: %w", err)
		}
	}
	u, body, err := Sign(appKey, time.Now().Add(c.validity), method, fmt.Sprintf("%s%s", c.baseURL, route), requestBuf)
	if err != nil {
		return nil, fmt.Errorf("failed to sign request: %w", err)
	}
	return DoRequest(ctx, method, u, body, accept)
}

func (c *Client) signedRequestJSON(ctx context.Context, appKey types.PrivateKey, method, route string, data, resp any) error {
	body, err := c.signedRequestCustom(ctx, appKey, ApplicationJSON, method, route, data)
	if err != nil {
		return err
	}
	defer io.Copy(io.Discard, body)
	defer body.Close()

	if resp == nil {
		return nil
	}
	return json.NewDecoder(body).Decode(resp)
}

func (c *Client) signedRequestBinary(ctx context.Context, appKey types.PrivateKey, method, route string, data any, resp types.DecoderFrom) error {
	body, err := c.signedRequestCustom(ctx, appKey, ApplicationOctetStream, method, route, data)
	if err != nil {
		return err
	}
	defer io.Copy(io.Discard, body)
	defer body.Close()

	d := types.NewDecoder(io.LimitedReader{R: body, N: math.MaxInt64})
	resp.DecodeFrom(d)
	return d.Err()
}

func (c *Client) Hosts(ctx context.Context, appKey types.PrivateKey, opts ...api.URLQueryParameterOption) (hosts []hosts.HostInfo, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}

	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/hosts?"+values.Encode(), nil, &hosts)
	return
}

func (c *Client) PinSlabs(ctx context.Context, appKey types.PrivateKey, params ...slabs.SlabPinParams) (slabIDs []slabs.SlabID, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodPost, "/slabs", params, &slabIDs)
	return
}

func (c *Client) UnpinSlab(ctx context.Context, appKey types.PrivateKey, slabID slabs.SlabID) error {
	return c.signedRequestJSON(ctx, appKey, http.MethodDelete, fmt.Sprintf("/slabs/%s", slabID), nil, nil)
}

func (c *Client) Slab(ctx context.Context, appKey types.PrivateKey, slabID slabs.SlabID) (s slabs.PinnedSlab, err error) {
	err = c.signedRequestBinary(ctx, appKey, http.MethodGet, fmt.Sprintf("/slabs/%s", slabID), nil, &s)
	return
}

func (c *Client) PruneSlabs(ctx context.Context, appKey types.PrivateKey, opts ...api.URLQueryParameterOption) error {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}
	path := "/slabs/prune"
	if q := values.Encode(); q != "" {
		path += "?" + q
	}
	return c.signedRequestJSON(ctx, appKey, http.MethodPost, path, nil, nil)
}

func (c *Client) SlabIDs(ctx context.Context, appKey types.PrivateKey, opts ...api.URLQueryParameterOption) (resp []slabs.SlabID, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}

	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/slabs?"+values.Encode(), nil, &resp)
	return
}

func (c *Client) Object(ctx context.Context, appKey types.PrivateKey, objectID types.Hash256) (resp slabs.SealedObject, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, fmt.Sprintf("/objects/%s", objectID), nil, &resp)
	return
}

func (c *Client) ObjectHosts(ctx context.Context, appKey types.PrivateKey, objectID types.Hash256) (resp []hosts.HostInfo, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, fmt.Sprintf("/objects/%s/hosts", objectID), nil, &resp)
	return
}

func (c *Client) ListObjects(ctx context.Context, appKey types.PrivateKey, cursor slabs.Cursor, limit int) (resp []slabs.ObjectEvent, err error) {
	values := url.Values{}
	values.Set("limit", fmt.Sprintf("%d", limit))
	values.Set("after", cursor.After.Format(time.RFC3339Nano))
	values.Set("key", cursor.Key.String())

	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/objects?"+values.Encode(), nil, &resp)
	return
}

func (c *Client) PinObject(ctx context.Context, appKey types.PrivateKey, obj slabs.SealedObject) (err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodPost, "/objects", obj.PinRequest(), nil)
	return
}

func (c *Client) DeleteObject(ctx context.Context, appKey types.PrivateKey, key types.Hash256) (err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodDelete, fmt.Sprintf("/objects/%s", key), nil, nil)
	return
}

func (c *Client) Account(ctx context.Context, appKey types.PrivateKey) (resp AccountResponse, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/account", nil, &resp)
	return
}

func (c *Client) AddSharingKey(ctx context.Context, appKey types.PrivateKey, req sharing.KeyRequest) (key sharing.Key, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodPost, "/sharing", req, &key)
	return
}

func (c *Client) SharingKey(ctx context.Context, appKey types.PrivateKey, publicKey types.PublicKey) (key sharing.Key, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, fmt.Sprintf("/sharing/%s", publicKey), nil, &key)
	return
}

func (c *Client) SharingKeys(ctx context.Context, appKey types.PrivateKey, opts ...api.URLQueryParameterOption) (keys []sharing.Key, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}

	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/sharing?"+values.Encode(), nil, &keys)
	return
}

func (c *Client) DeleteSharingKey(ctx context.Context, appKey types.PrivateKey, publicKey types.PublicKey) error {
	return c.signedRequestJSON(ctx, appKey, http.MethodDelete, fmt.Sprintf("/sharing/%s", publicKey), nil, nil)
}

func (c *Client) AddSharedObject(ctx context.Context, appKey types.PrivateKey, sharingKey types.PublicKey, req sharing.SharedObjectRequest) error {
	return c.signedRequestJSON(ctx, appKey, http.MethodPost, fmt.Sprintf("/sharing/%s/objects", sharingKey), req, nil)
}

func (c *Client) DeleteSharedObject(ctx context.Context, appKey types.PrivateKey, sharingKey types.PublicKey, objectKey types.Hash256) error {
	return c.signedRequestJSON(ctx, appKey, http.MethodDelete, fmt.Sprintf("/sharing/%s/objects/%s", sharingKey, objectKey), nil, nil)
}

func (c *Client) SharingKeyObjects(ctx context.Context, appKey types.PrivateKey, sharingKey types.PublicKey, opts ...api.URLQueryParameterOption) (objects []slabs.SealedObject, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, fmt.Sprintf("/sharing/%s/objects?%s", sharingKey, values.Encode()), nil, &objects)
	return
}

func (c *Client) SharedStats(ctx context.Context, sharingKey types.PrivateKey) (stats sharing.KeyStats, err error) {
	err = c.signedRequestJSON(ctx, sharingKey, http.MethodGet, "/shared", nil, &stats)
	return
}

func (c *Client) SharedObjects(ctx context.Context, sharingKey types.PrivateKey, opts ...api.URLQueryParameterOption) (objects []slabs.SealedObject, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}
	err = c.signedRequestJSON(ctx, sharingKey, http.MethodGet, "/shared/objects?"+values.Encode(), nil, &objects)
	return
}

func (c *Client) SharedObjectByID(ctx context.Context, sharingKey types.PrivateKey, objectKey types.Hash256) (obj slabs.SealedObject, err error) {
	err = c.signedRequestJSON(ctx, sharingKey, http.MethodGet, fmt.Sprintf("/shared/objects/%s", objectKey), nil, &obj)
	return
}

func (c *Client) SharedHosts(ctx context.Context, sharingKey types.PrivateKey, opts ...api.URLQueryParameterOption) (sharedHosts []SharedHost, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}
	err = c.signedRequestJSON(ctx, sharingKey, http.MethodGet, "/shared/hosts?"+values.Encode(), nil, &sharedHosts)
	return
}

func (c *Client) ShareURL(appKey types.PrivateKey, objectKey types.Hash256, masterKey []byte, validUntil time.Time, linkID string) (string, error) {
	u, _, err := Sign(appKey, validUntil, http.MethodGet, fmt.Sprintf("%s/objects/%s/shared", c.baseURL, objectKey), nil)
	if err != nil {
		return "", fmt.Errorf("failed to sign request: %w", err)
	}
	if linkID != "" {
		q := u.Query()
		q.Set("sl", linkID)
		u.RawQuery = q.Encode()
	}
	u.Fragment = fmt.Sprintf("encryption_key=%s", base64.URLEncoding.EncodeToString(masterKey))
	return u.String(), nil
}

func (c *Client) CreateSharedObjectURL(ctx context.Context, appKey types.PrivateKey, objectKey types.Hash256, masterKey []byte, validUntil time.Time) (string, error) {
	return c.ShareURL(appKey, objectKey, masterKey, validUntil, "")
}

func (c *Client) CreateShareLink(ctx context.Context, appKey types.PrivateKey, objectKey types.Hash256, req slabs.ShareLinkRequest) (link slabs.ShareLink, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodPost, fmt.Sprintf("/objects/%s/share-links", objectKey), req, &link)
	return
}

func (c *Client) ShareLinks(ctx context.Context, appKey types.PrivateKey, opts ...api.URLQueryParameterOption) (links []slabs.ShareLink, err error) {
	values := url.Values{}
	for _, opt := range opts {
		opt(values)
	}
	err = c.signedRequestJSON(ctx, appKey, http.MethodGet, "/share-links?"+values.Encode(), nil, &links)
	return
}

func (c *Client) RevokeShareLink(ctx context.Context, appKey types.PrivateKey, id string) (link slabs.ShareLink, err error) {
	err = c.signedRequestJSON(ctx, appKey, http.MethodDelete, fmt.Sprintf("/share-links/%s", id), nil, &link)
	return
}

func (c *Client) SharedObject(ctx context.Context, sharedURL string) (slabs.SharedObject, []byte, error) {
	u, err := url.Parse(sharedURL)
	if err != nil {
		return slabs.SharedObject{}, nil, fmt.Errorf("failed to parse shared URL: %w", err)
	}
	if !(strings.HasPrefix(u.Path, "/objects/") && strings.HasSuffix(u.Path, "/shared")) {
		return slabs.SharedObject{}, nil, fmt.Errorf("path must start with '/objects/' and end with '/shared'")
	}
	values, err := url.ParseQuery(u.Fragment)
	if err != nil {
		return slabs.SharedObject{}, nil, fmt.Errorf("failed to parse URL fragment: %w", err)
	}

	keyStr := values.Get("encryption_key")
	encryptionKey := make([]byte, 32)
	n, err := base64.URLEncoding.Decode(encryptionKey, []byte(keyStr))
	if err != nil {
		return slabs.SharedObject{}, nil, fmt.Errorf("invalid base64 encoding for encryption key: %w", err)
	} else if n != 32 {
		return slabs.SharedObject{}, nil, fmt.Errorf("missing encryption key")
	}

	u.Fragment = ""
	var obj slabs.SharedObject
	resp, err := DoRequest(ctx, http.MethodGet, u, nil, ApplicationJSON)
	if err != nil {
		return slabs.SharedObject{}, nil, fmt.Errorf("failed to fetch shared object: %w", err)
	}
	defer io.Copy(io.Discard, resp)
	defer resp.Close()

	dec := json.NewDecoder(resp)
	err = dec.Decode(&obj)
	return obj, encryptionKey, err
}

func (c *Client) RequestAppConnection(ctx context.Context, ephemeralKey types.PrivateKey, info Info, options ...RequestAppConnectionOption) (resp RegisterAppResponse, err error) {
	var opts requestAppConnectionOptions
	for _, option := range options {
		option(&opts)
	}
	if opts.preAuthorizedKey != nil && len(opts.preAuthorizedKey) != ed25519.PrivateKeySize {
		return RegisterAppResponse{}, errors.New("invalid pre-authorized private key")
	}

	request := RegisterAppRequest{Info: info}
	if opts.preAuthorizedKey != nil {
		request.PreAuthorizedKey = opts.preAuthorizedKey.PublicKey()
		proofHash := PreAuthorizationHash(ephemeralKey.PublicKey(), request)
		request.PreAuthorizationSignature = opts.preAuthorizedKey.SignHash(proofHash)
	}

	requestBuf, err := json.Marshal(request)
	if err != nil {
		return RegisterAppResponse{}, fmt.Errorf("failed to marshal request data: %w", err)
	}

	u, reqBody, err := Sign(ephemeralKey, time.Now().Add(c.validity), http.MethodPost, fmt.Sprintf("%s/auth/connect", c.baseURL), requestBuf)
	if err != nil {
		return RegisterAppResponse{}, fmt.Errorf("failed to sign request: %w", err)
	}

	respBody, err := DoRequest(ctx, http.MethodPost, u, reqBody, ApplicationJSON)
	if err != nil {
		return RegisterAppResponse{}, err
	}
	defer io.Copy(io.Discard, respBody)
	defer respBody.Close()
	err = json.NewDecoder(respBody).Decode(&resp)
	return
}

func (c *Client) RequestStatus(ctx context.Context, ephemeralKey types.PrivateKey, statusURL string) (status AuthConnectStatusResponse, err error) {
	u, _, err := Sign(ephemeralKey, time.Now().Add(c.validity), http.MethodGet, statusURL, nil)
	if err != nil {
		return AuthConnectStatusResponse{}, fmt.Errorf("failed to sign request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return AuthConnectStatusResponse{}, fmt.Errorf("failed to create request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return AuthConnectStatusResponse{}, fmt.Errorf("failed to check app auth: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		return AuthConnectStatusResponse{}, ErrUserRejected
	case http.StatusOK:
		err = json.NewDecoder(resp.Body).Decode(&status)
		return
	default:
		buf, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if err != nil {
			return AuthConnectStatusResponse{}, fmt.Errorf("failed to read response error: %w", err)
		}
		return AuthConnectStatusResponse{}, fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, buf)
	}
}

func (c *Client) RegisterApp(ctx context.Context, registerURL string, ephemeralKey, appKey types.PrivateKey) error {
	u, err := url.Parse(registerURL)
	if err != nil {
		return fmt.Errorf("failed to parse register URL: %w", err)
	}

	pathPieces := strings.Split(u.Path, "/")
	if len(pathPieces) != 5 || pathPieces[4] != "register" {
		return fmt.Errorf("invalid register URL path: %s", u.Path)
	}
	requestID := pathPieces[3]

	requestBuf, err := json.Marshal(RegisterAppKeyRequest{
		AppKey:    appKey.PublicKey(),
		Signature: appKey.SignHash(RegisterAppKeyHash(ephemeralKey.PublicKey(), requestID)),
	})
	if err != nil {
		return fmt.Errorf("failed to marshal request data: %w", err)
	}

	u, body, err := Sign(ephemeralKey, time.Now().Add(c.validity), http.MethodPost, u.String(), requestBuf)
	if err != nil {
		return fmt.Errorf("failed to sign request: %w", err)
	}

	_, err = DoRequest(ctx, http.MethodPost, u, body, ApplicationJSON)
	return err
}

func (c *Client) CheckAppAuth(ctx context.Context, appKey types.PrivateKey) (bool, error) {
	u, body, err := Sign(appKey, time.Now().Add(c.validity), http.MethodGet, fmt.Sprintf("%s/auth/check", c.baseURL), nil)
	if err != nil {
		return false, fmt.Errorf("failed to sign request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), body)
	if err != nil {
		return false, fmt.Errorf("failed to create request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("failed to check app auth: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return false, nil
	case http.StatusNoContent:
		return true, nil
	default:
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if err != nil {
			return false, fmt.Errorf("failed to read response body: %w", err)
		}
		return false, fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, body)
	}
}

type ClientOption func(client *Client)

func WithValidity(validity time.Duration) ClientOption {
	return func(client *Client) {
		client.validity = validity
	}
}

func NewClient(address string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL:  address,
		validity: defaultValidity,
	}

	for _, opt := range opts {
		opt(c)
	}
	return c
}
