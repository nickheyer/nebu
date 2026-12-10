-- Create "oauth_clients" table
CREATE TABLE `oauth_clients` (
  `id` text NULL,
  `name` text NOT NULL DEFAULT '',
  `redirect_uris` text NOT NULL,
  `auth_method` text NOT NULL,
  `secret_hash` text NOT NULL DEFAULT '',
  `grant_types` text NOT NULL DEFAULT '[]',
  `response_types` text NOT NULL DEFAULT '[]',
  `scope` text NOT NULL DEFAULT '',
  `created_at` text NOT NULL,
  PRIMARY KEY (`id`)
);
-- Create "oauth_tokens" table
CREATE TABLE `oauth_tokens` (
  `id` text NULL,
  `family_id` text NOT NULL,
  `kind` text NOT NULL,
  `hash` text NOT NULL,
  `client_id` text NOT NULL,
  `provider` text NOT NULL,
  `subject` text NOT NULL,
  `owner` text NOT NULL,
  `email` text NOT NULL DEFAULT '',
  `role` text NOT NULL,
  `scopes` text NOT NULL,
  `resource` text NOT NULL DEFAULT '',
  `created_at` text NOT NULL,
  `expires_at` text NOT NULL,
  `revoked_at` text NULL,
  PRIMARY KEY (`id`)
);
-- Create index "oauth_tokens_hash" to table: "oauth_tokens"
CREATE UNIQUE INDEX `oauth_tokens_hash` ON `oauth_tokens` (`hash`);
-- Create index "oauth_tokens_family" to table: "oauth_tokens"
CREATE INDEX `oauth_tokens_family` ON `oauth_tokens` (`family_id`);
-- Create index "oauth_tokens_owner" to table: "oauth_tokens"
CREATE INDEX `oauth_tokens_owner` ON `oauth_tokens` (`provider`, `subject`);
