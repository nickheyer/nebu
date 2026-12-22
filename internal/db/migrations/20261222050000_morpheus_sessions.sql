-- Create "morpheus_sessions" table
CREATE TABLE `morpheus_sessions` (
  `id` text NULL,
  `provider` text NOT NULL,
  `subject` text NOT NULL,
  `title` text NOT NULL DEFAULT '',
  `model` text NOT NULL DEFAULT '',
  `turn_count` integer NOT NULL DEFAULT 0,
  `body` text NOT NULL DEFAULT '{}',
  `created_at` text NOT NULL,
  `updated_at` text NOT NULL,
  PRIMARY KEY (`id`)
);
-- Create index "morpheus_sessions_owner" to table: "morpheus_sessions"
CREATE INDEX `morpheus_sessions_owner` ON `morpheus_sessions` (`provider`, `subject`, `updated_at`);
