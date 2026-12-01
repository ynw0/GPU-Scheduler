package store

import "context"

type AssistantSettings struct {
	BaseURL string
	APIKey  string
	Model   string
}

func (a AssistantSettings) Enabled() bool {
	return a.BaseURL != "" && a.APIKey != "" && a.Model != ""
}

func (s *Store) AssistantSettings(ctx context.Context) (AssistantSettings, error) {
	var item AssistantSettings
	err := s.db.QueryRowContext(ctx, `SELECT base_url, api_key, model FROM assistant_settings WHERE id=1`).Scan(&item.BaseURL, &item.APIKey, &item.Model)
	return item, err
}

func (s *Store) SaveAssistantSettings(ctx context.Context, item AssistantSettings) error {
	_, err := s.db.ExecContext(ctx, `UPDATE assistant_settings SET base_url=?, api_key=?, model=? WHERE id=1`, item.BaseURL, item.APIKey, item.Model)
	return err
}
