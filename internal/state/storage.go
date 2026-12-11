package state

import "time"

type RepositoryStorage struct {
	UsedBytes           int64     `json:"usedBytes"`
	FreeBytes           int64     `json:"freeBytes"`
	QuotaBytes          int64     `json:"quotaBytes"`
	QuotaRemainingBytes int64     `json:"quotaRemainingBytes"`
	Maintenance         string    `json:"maintenance"`
	ObservedAt          time.Time `json:"observedAt"`
	ErrorCode           string    `json:"errorCode,omitempty"`
}
