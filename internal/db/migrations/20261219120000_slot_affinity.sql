-- Add column "affinity" to table: "slots"
ALTER TABLE `slots` ADD COLUMN `affinity` text NOT NULL DEFAULT '';
-- Add column "affinity" to table: "instances"
ALTER TABLE `instances` ADD COLUMN `affinity` text NOT NULL DEFAULT '';
