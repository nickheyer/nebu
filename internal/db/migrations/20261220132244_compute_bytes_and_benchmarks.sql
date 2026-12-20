-- Add column "compute_bytes" to table: "instance_plans"
ALTER TABLE `instance_plans` ADD COLUMN `compute_bytes` integer NOT NULL DEFAULT 0;
-- Create "benchmarks" table
CREATE TABLE `benchmarks` (
  `id` text NULL,
  `name` text NOT NULL DEFAULT '',
  `kind` integer NOT NULL DEFAULT 0,
  `state` integer NOT NULL DEFAULT 0,
  `task_id` text NOT NULL DEFAULT '',
  `slot_id` text NOT NULL DEFAULT '',
  `instance_id` text NOT NULL DEFAULT '',
  `repo` text NOT NULL DEFAULT '',
  `weight_group` text NOT NULL DEFAULT '',
  `runtime_id` text NOT NULL DEFAULT '',
  `install_id` text NOT NULL DEFAULT '',
  `created_at` text NOT NULL,
  `finished_at` text NULL,
  `record` blob NOT NULL,
  PRIMARY KEY (`id`)
);
-- Create index "benchmarks_by_created" to table: "benchmarks"
CREATE INDEX `benchmarks_by_created` ON `benchmarks` (`created_at`);
-- Create index "benchmarks_by_slot" to table: "benchmarks"
CREATE INDEX `benchmarks_by_slot` ON `benchmarks` (`slot_id`, `created_at`);
-- Create index "benchmarks_by_install" to table: "benchmarks"
CREATE INDEX `benchmarks_by_install` ON `benchmarks` (`install_id`, `created_at`);
