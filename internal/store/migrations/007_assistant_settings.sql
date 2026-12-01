CREATE TABLE assistant_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    base_url TEXT NOT NULL,
    api_key TEXT NOT NULL,
    model TEXT NOT NULL
);

INSERT INTO assistant_settings(id, base_url, api_key, model) VALUES (1, '', '', '');

INSERT OR IGNORE INTO role_permissions(role, permission) VALUES ('Admin', 'admin.assistant');
