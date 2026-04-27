package observers

import (
	"github.com/f2w00/safeClaw/config"
	"github.com/f2w00/safeClaw/internal/database"
	"github.com/f2w00/safeClaw/internal/service/conversation"
	"github.com/f2w00/safeClaw/pkg/agent/hooks/observer"
	"go.uber.org/zap"
)

// NewSQLiteObserverFromConfig 从配置创建 SQLiteObserver
func NewSQLiteObserverFromConfig(cfg *config.Config, logger *zap.Logger, filter *observer.ObserverFilter) (*SQLiteObserver, error) {
	dbConfig := database.NewConfigFromConfig(cfg)
	if dbConfig == nil {
		return nil, nil
	}

	dbClient, err := database.NewClient(dbConfig)
	if err != nil {
		return nil, err
	}

	if err := dbClient.InitSchema(); err != nil {
		dbClient.Close()
		return nil, err
	}

	repo := conversation.NewRepository(dbClient.DB())
	convService := conversation.NewService(repo)

	return NewSQLiteObserver(logger, filter,
		WithDBClient(dbClient),
		WithDedupRepository(repo),
		WithConversationCreator(convService),
	), nil
}
