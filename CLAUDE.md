# Project rules

## Releases
- Every release commit includes a fresh vrek export. Before tagging a release, run
  `vrek_export` with `out` set to `<repo>/vrek/workspace.ndjson` (absolute path) and
  commit that file in the same commit as the release (or the commit the tag points at).
- The live vrek database (`.vrek/`) stays gitignored; the NDJSON export is the only
  copy of the knowledge graph that goes into git. Restore with `vrek_import`.
- Between releases, don't commit the export unless asked.
