-- Put back the image size, image count and upload limit every bot saved before the migration carried when it named none
UPDATE `bots` SET `spec` = json_set(`spec`, '$.media.image_size', '1024x1024') WHERE json_extract(`spec`, '$.media.image_size') IS NULL;
UPDATE `bots` SET `spec` = json_set(`spec`, '$.media.image_count', 1) WHERE json_extract(`spec`, '$.media.image_count') IS NULL;
UPDATE `bots` SET `spec` = json_set(`spec`, '$.media.max_upload_bytes', '10485760') WHERE json_extract(`spec`, '$.media.max_upload_bytes') IS NULL;
