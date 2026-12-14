# Changelog

## 1.1.0

- New: uninstall.sh
- Uses fewer tokens: shorter tool descriptions, short status, long command output is cut (the full text is kept in ~/claude/.tmp for an hour, then deleted), read_file reads 12,000 characters by default and can read line ranges, job_output only shows new output and can wait for a job to finish
- New tool apply_patch: Claude sends only the changed lines of a file

## 1.0.0

- First public version: simple Phone Terminal with an allow list.
