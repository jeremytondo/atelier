# Private Mac test console

For owner setup and approval, follow `atelier skill show mac-test-setup`. The helper’s ad hoc signature supplies the virtualization entitlement. The owner pins the exact signed binary separately.

After changing browser input, run `node internal/mactest/console_test.mjs` from the repository root to check gestures without starting a VM.

Keep the helper out of the guest. The service supplies the private clone, locks and pipes. Never redirect its streams to files or run it against a working base.

The service runs the helper without arguments from the private Tart workspace. File descriptor 4 holds the probe directory lock. The guest has no network device. The only guest agent transport is a private Unix socket bridged to vsock port 8080. Stdin carries bounded JSON input and frame requests. Stdout carries only length-prefixed guest JPEG frames. Losing stdin stops the VM. Only a clean guest shutdown can return success.

After an interruption inspect private `~/.tart/atelier-console-*` runtime directories along with the job’s cleanup status. Confirm the helper has exited before removing any known residue.
