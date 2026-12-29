ALTER TABLE memory_versions ADD COLUMN disclosure_level TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_versions ADD COLUMN shared_content TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_versions ADD COLUMN approved_by_provider INTEGER NOT NULL DEFAULT 0;

ALTER TABLE memories ADD COLUMN disclosure_level TEXT NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN shared_content TEXT NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN approved_by_provider INTEGER NOT NULL DEFAULT 0;
