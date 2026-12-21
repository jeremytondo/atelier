# Private Mac test console

Only the Mac owner installs this optional helper. Review the source and entitlement on the same revision as Core. Build locally on Apple silicon with Xcode 26. The ad hoc signature supplies the virtualization entitlement. The owner pins the exact signed binary separately.

From this directory, while the test slot is idle, build to a new private directory.

```sh
dir=$(mktemp -d)
xcrun swiftc -swift-version 5 -parse-as-library -O Console.swift -o "$dir/mac-test-console"
codesign --force --sign - --entitlements Console.entitlements.plist "$dir/mac-test-console"
codesign --verify --strict "$dir/mac-test-console"
shasum -a 256 "$dir/mac-test-console"
```

After reviewing the result, install it with `install -m 700 "$dir/mac-test-console" ~/.config/atelier/mac-test-console`. Pin the SHA-256 as `console.helper_sha256` in the private host policy. Repin after each authorized rebuild. Use `atelier skill show mac-test-setup` for the device, app and installer rules.

Keep the helper out of the guest. The service supplies the private clone, locks and pipes. Never redirect its streams to files or run it against a working base.

Use the guest’s US input source. The phone keyboard accepts single printable ASCII characters. Return, Backspace, Tab and Esc have separate controls.

The service runs the helper without arguments from the private Tart workspace. File descriptor 4 holds the probe directory lock. The guest has no network device. The only guest agent transport is a private Unix socket bridged to vsock port 8080. Stdin carries bounded JSON input and frame requests. Stdout carries only length-prefixed guest JPEG frames. Losing stdin stops the VM. Only a clean guest shutdown can return success.

After an interruption inspect private `~/.tart/atelier-console-*` runtime directories along with the job’s cleanup status. Confirm the helper has exited before removing any known residue.
