BEGIN TRANSACTION;
CREATE TABLE merges(id INTEGER PRIMARY KEY, data TEXT NOT NULL, state TEXT NOT NULL,
                                            cursor INTEGER NOT NULL, task TEXT NOT NULL, kind TEXT NOT NULL);
INSERT INTO "merges" VALUES(1,'{"steps":[{"op":["write",["plain"],["100644","e08507fa1157e08c62a323911cd1792b64c48ed0"]],"before":{"plain":{"node":["100644","4b48deed3a433909bfd6b6ab3d4b91348b6af464"],"svn":["normal","1",null,null,null],"props":{},"changelist":null}},"after":{"plain":{"node":["100644","e08507fa1157e08c62a323911cd1792b64c48ed0"],"svn":["normal","1",null,null,null],"props":{},"changelist":null}}}],"before":{"plain":{"node":["100644","4b48deed3a433909bfd6b6ab3d4b91348b6af464"],"svn":["normal","1",null,null,null],"props":{},"changelist":null}},"after":{"plain":{"node":["100644","e08507fa1157e08c62a323911cd1792b64c48ed0"],"svn":["normal","1",null,null,null],"props":{},"changelist":null}},"task":"existing","kind":"merge","state":"pending","cursor":0,"previous":{"anchor":"af8b8c562cb73c972bf39a9188208765b03d7552","base_overlay":{},"base_props":{},"base_dirs":[],"last_merge":null,"state":"ready"},"next_anchor":{"anchor":"9e6bcd4f2ab66c5134c941d7f8e080dca3563176","base_dirs":[],"base_overlay":{},"base_props":{},"state":"merged","tip_props":{},"work_props":{}}}','applied',1,'existing','merge');
CREATE TABLE project(uuid TEXT, url TEXT);
CREATE TABLE snapshots(task TEXT, commit_id TEXT, data TEXT, PRIMARY KEY(task, commit_id));
INSERT INTO "snapshots" VALUES('existing','af8b8c562cb73c972bf39a9188208765b03d7552','{"dirs":[],"props":{}}');
INSERT INTO "snapshots" VALUES('existing','9e6bcd4f2ab66c5134c941d7f8e080dca3563176','{"dirs":[],"props":{}}');
CREATE TABLE tasks(name TEXT PRIMARY KEY, data TEXT NOT NULL);
INSERT INTO "tasks" VALUES('existing','{"name":"existing","config":{"include":["."],"shared":[],"exclude":[]},"boundaries":[],"baseline":"af8b8c562cb73c972bf39a9188208765b03d7552","anchor":"9e6bcd4f2ab66c5134c941d7f8e080dca3563176","tip":"9e6bcd4f2ab66c5134c941d7f8e080dca3563176","base_overlay":{},"tip_overlay":{},"base_props":{},"tip_props":{},"work_props":{},"state":"merged","base_dirs":[],"tip_dirs":[],"checkpoints":[{"commit":"9e6bcd4f2ab66c5134c941d7f8e080dca3563176","message":"v1"}],"created":1795749585,"last_merge":1}');
CREATE INDEX merge_state ON merges(state);
COMMIT;
