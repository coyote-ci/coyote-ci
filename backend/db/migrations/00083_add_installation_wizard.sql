-- +goose Up
CREATE TABLE installation_wizard (
    epoch bigint PRIMARY KEY CHECK (epoch > 0),
    progress jsonb NOT NULL CHECK (jsonb_typeof(progress) = 'object')
);

-- +goose Down
DROP TABLE installation_wizard;