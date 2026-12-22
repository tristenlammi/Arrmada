-- 0364_retire_native_mam: does nothing now. For nine days on main (12 to 21 December 2026)
-- it switched off the built-in MyAnonaMouse indexers and deleted their saved sessions,
-- because the integration had been removed. The integration is back and no release was made
-- without it, so someone updating from v0.6.0 or earlier must keep theirs untouched.
--
-- The file stays so the version numbers don't shift. A database that ran the old one keeps
-- its record of it and never runs this; 0365 tidies up the rows it changed.
SELECT 1;
