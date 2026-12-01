-- Add column "serving_bytes" to table: "instance_plans"
ALTER TABLE `instance_plans` ADD COLUMN `serving_bytes` integer NOT NULL DEFAULT 0;
