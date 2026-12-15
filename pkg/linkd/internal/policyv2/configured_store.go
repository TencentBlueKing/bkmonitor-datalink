package policyv2

import (
	"fmt"
	"time"

	"linkd/internal/config"
)

// NewConfiguredESStore uses the same index namespace and credentials in the publisher and Handle.
func NewConfiguredESStore(storage *config.StorageConfig) (*ESStore, error) {
	if storage == nil || storage.Elasticsearch == nil {
		return nil, fmt.Errorf("handle policy catalog requires Elasticsearch storage")
	}
	es := storage.Elasticsearch
	cfg := ESStoreConfig{Addresses: es.Addresses, IndexPrefix: es.IndexPrefix, APIKey: es.APIKey, Timeout: 10 * time.Second}
	if es.BasicAuth != nil {
		cfg.BasicUsername = es.BasicAuth.Username
		cfg.BasicPassword = es.BasicAuth.Password
	}
	if es.NumberOfShards != nil {
		cfg.NumberOfShards = *es.NumberOfShards
	}
	if es.NumberOfReplicas != nil {
		cfg.NumberOfReplicas = *es.NumberOfReplicas
	}
	return NewESStore(cfg)
}
