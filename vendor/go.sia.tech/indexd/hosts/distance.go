package hosts

import (
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/geoip"
)

type SpacedSet struct {
	minDistanceKm float64
	selected      map[types.PublicKey]geoip.Location
}

func NewSpacedSet(minDistanceKm float64) *SpacedSet {
	return &SpacedSet{
		minDistanceKm: minDistanceKm,
		selected:      make(map[types.PublicKey]geoip.Location),
	}
}

func (s *SpacedSet) Add(h Host) bool {
	if s.CanAddHost(h) {
		s.selected[h.PublicKey] = h.Location()
		return true
	}
	return false
}

func (s *SpacedSet) CanAddHost(h Host) bool {
	if _, exists := s.selected[h.PublicKey]; exists {
		return false
	}

	if s.minDistanceKm > 0 {
		location := h.Location()
		for _, other := range s.selected {
			distance := location.HaversineDistanceKm(other)
			if distance < s.minDistanceKm {
				return false
			}
		}
	}

	return true
}
