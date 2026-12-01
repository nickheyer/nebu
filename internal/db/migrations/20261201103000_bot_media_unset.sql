-- Clear the image size, image count and upload limit the daemon once wrote into every bot saved without them, so a bot that names none sends no size or count, its images made at what the runtime's launch set, and posts a file of any size
UPDATE `bots` SET `spec` = json_remove(`spec`, '$.media.image_size') WHERE json_extract(`spec`, '$.media.image_size') = '1024x1024';
UPDATE `bots` SET `spec` = json_remove(`spec`, '$.media.image_count') WHERE json_extract(`spec`, '$.media.image_count') = 1;
UPDATE `bots` SET `spec` = json_remove(`spec`, '$.media.max_upload_bytes') WHERE CAST(json_extract(`spec`, '$.media.max_upload_bytes') AS INTEGER) = 10485760;
