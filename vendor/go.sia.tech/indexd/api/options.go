package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.sia.tech/coreutils/chain"
	"go.sia.tech/jape"
)

const (
	defaultLimit = 100

	MaxLimit = 500

	DefaultSlabPruneCutoff = 72 * time.Hour
)

var (
	ErrInvalidOffset = errors.New("offset must be non-negative")

	ErrInvalidCursor = errors.New("cursor must be non-negative")

	ErrInvalidLimit = fmt.Errorf("limit must be between 1 and %d", MaxLimit)

	ErrInvalidSortPair = fmt.Errorf("'sortby' must be a valid field and 'desc' must be a boolean")

	ErrMissingSortPair = errors.New("must provide both 'sortby' and 'desc' parameters")
)

type URLQueryParameterOption func(url.Values)

func WithOffset(offset int) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("offset", fmt.Sprint(offset))
	}
}

func WithLimit(limit int) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("limit", fmt.Sprint(limit))
	}
}

func WithConnectKey(connectKey string) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("connectkey", connectKey)
	}
}

func WithProtocol(protocol chain.Protocol) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("protocol", fmt.Sprint(protocol))
	}
}

func WithCountry(countryCode string) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("country", countryCode)
	}
}

func WithBefore(t time.Time) URLQueryParameterOption {
	return func(q url.Values) {
		q.Set("before", t.Format(time.RFC3339Nano))
	}
}

func parseLimit(jc jape.Context) (limit int, ok bool) {
	limit = defaultLimit
	if jc.DecodeForm("limit", &limit) != nil {
		return 0, false
	} else if limit < 1 || limit > MaxLimit {
		jc.Error(ErrInvalidLimit, http.StatusBadRequest)
		return 0, false
	}
	return limit, true
}

func ParseOffsetLimit(jc jape.Context) (offset int, limit int, ok bool) {
	if jc.DecodeForm("offset", &offset) != nil {
		return 0, 0, false
	} else if offset < 0 {
		jc.Error(ErrInvalidOffset, http.StatusBadRequest)
		return 0, 0, false
	}

	limit, ok = parseLimit(jc)
	if !ok {
		return 0, 0, false
	}
	return offset, limit, true
}

func ParseCursorLimit(jc jape.Context) (cursor int64, limit int, ok bool) {
	if jc.DecodeForm("cursor", &cursor) != nil {
		return 0, 0, false
	} else if cursor < 0 {
		jc.Error(ErrInvalidCursor, http.StatusBadRequest)
		return 0, 0, false
	}

	limit, ok = parseLimit(jc)
	if !ok {
		return 0, 0, false
	}
	return cursor, limit, true
}

type SortOption struct {
	Field      string
	Descending bool
}

func ParseSortOptions(jc jape.Context) (sorts []SortOption, ok bool) {
	sortBy := jc.Request.Form["sortby"]
	sortDesc := jc.Request.Form["desc"]
	if len(sortBy)+len(sortDesc) == 0 {
		return nil, true
	} else if len(sortBy) != len(sortDesc) {
		jc.Error(ErrMissingSortPair, http.StatusBadRequest)
		return nil, false
	}
	sorts = make([]SortOption, len(sortBy))
	for i := range sortBy {

		if sortBy[i] == "" {
			jc.Error(fmt.Errorf("%w: sortby is required", ErrInvalidSortPair), http.StatusBadRequest)
			return nil, false
		}

		desc, err := strconv.ParseBool(sortDesc[i])
		if err != nil {
			jc.Error(fmt.Errorf("%w: invalid desc value %q", ErrInvalidSortPair, sortDesc[i]), http.StatusBadRequest)
			return nil, false
		}
		sorts[i] = SortOption{
			Field:      sortBy[i],
			Descending: desc,
		}
	}
	return sorts, true
}
