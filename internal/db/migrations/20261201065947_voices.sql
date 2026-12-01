-- Create "voices" table
CREATE TABLE `voices` (
  `id` text NULL,
  `provider` text NOT NULL,
  `subject` text NOT NULL,
  `name` text NOT NULL,
  `kind` integer NOT NULL DEFAULT 0,
  `shared` integer NOT NULL DEFAULT 0,
  `body` text NOT NULL DEFAULT '{}',
  `digest` text NOT NULL DEFAULT '',
  `created_at` text NOT NULL,
  `updated_at` text NOT NULL,
  PRIMARY KEY (`id`)
);
-- Create index "voices_owner_name" to table: "voices"
CREATE UNIQUE INDEX `voices_owner_name` ON `voices` (`provider`, `subject`, `name`);
-- Create index "voices_shared" to table: "voices"
CREATE INDEX `voices_shared` ON `voices` (`shared`, `name`);
-- Create index "voices_digest" to table: "voices"
CREATE INDEX `voices_digest` ON `voices` (`digest`);
