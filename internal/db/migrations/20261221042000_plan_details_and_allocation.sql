-- Add column "allocation" to table: "instances"
ALTER TABLE `instances` ADD COLUMN `allocation` text NOT NULL DEFAULT '';
-- Add column "detail_json" to table: "instance_plans"
ALTER TABLE `instance_plans` ADD COLUMN `detail_json` text NOT NULL DEFAULT '';
