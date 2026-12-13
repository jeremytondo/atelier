# Atelier for Mac

- Test live window and Space changes only on disposable Desktops and saved test windows, never on the user's own; unit tests do not verify macOS focus or Space changes.
- Never kill an app by name or pattern—only stop a process you started.
- If `codesign` fails with `errSecInternalComponent` over SSH, run the suite in the logged-in Mac user's session (Aqua). Verify the signing tests ran without skips. Leave keychain settings unchanged.
