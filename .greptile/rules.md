# Review backup, restore and profile changes

- Start the scheduled backup and a manual backup together. Check that each
  owns its staging files and that a failed copy cannot replace the last
  recoverable snapshot. Distinguish a missing profile from an unreadable one.
- For a live database, account for pending writes and changes during the
  snapshot. A damaged or incomplete copy must surface as such wherever
  a user chooses a backup.
- Restore a snapshot that lacks a folder now present on disk, then undo it.
  Check what the safety copy actually captured before any overwrite. Include
  a failed folder copy, a symlinked parent and a long filename. Confirm that
  unrelated data survives and writes stay within the chosen profile.
- Change the target profile or reopen the browser between planning and the
  write. Verify that the final operation still respects the selected browser,
  account and sign-out warning. Distinguish persistent permission errors
  from a stalled process before restarting a companion.

Describe the trigger and resulting data loss or incorrect state. Use synthetic
profile names and redacted examples in comments.
