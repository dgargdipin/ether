package plugins

import "context"

// DeliveryProtectedData returns every installed plugin's source URL and any
// saved, environment-backed, or derived plugin secrets so direct media
// delivery never redirects a viewer to a URL carrying plugin credentials.
// Errors are returned directly so callers fail closed.
func (m *Manager) DeliveryProtectedData(ctx context.Context) (urls []string, secrets []string, err error) {
	if m == nil || m.store == nil {
		return nil, nil, nil
	}
	records, err := m.store.list(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, record := range records {
		if record.SourceURL != "" {
			urls = append(urls, record.SourceURL)
		}
		row, err := m.store.requestSettings(ctx, record.ID)
		if err != nil {
			return nil, nil, err
		}
		names := secretFieldNames(row.Schema, settingsSecrets(record))
		for field := range names {
			if _, valueFromEnv := contentEnvironment(record.Manifest, field); valueFromEnv != "" {
				secrets = append(secrets, valueFromEnv)
			}
			if secret, ok := row.Settings[field].(string); ok && secret != "" {
				secrets = append(secrets, secret)
			}
		}
		for name, sealed := range row.Secrets {
			secret, err := m.store.openSecret(record.ID, name, sealed)
			if err != nil {
				return nil, nil, err
			}
			if secret != "" {
				secrets = append(secrets, secret)
			}
		}
		derived, err := m.store.allDerivedSecrets(ctx, record.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, secret := range derived {
			if secret != "" {
				secrets = append(secrets, secret)
			}
		}
	}
	return urls, secrets, nil
}
