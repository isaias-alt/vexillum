# Antigravity (`agy`) soldier and commander verification checklist

Verified against `agy` 1.5.16 and `herdr` 0.9.5 on macOS arm64.

## Verified automatically (unit and golden tests)

- `soldier.HarnessFor("agy")` resolves to `AgyHarness` (`Binary() == "agy"`, `HerdrAgentKind() == "agy"`, `HerdrExtraArgs() == ["--dangerously-skip-permissions"]`, `QuestionModal() == false`).
- `ValidateModelEffort` accepts slugs from `agy models` (for example `gemini-4-neon-high`, `claude-sonnet-5-5-medium`, `gemini-3.8-flash-low`, `gpt-oss-120b-medium`) and `--effort` values `low`, `medium`, `high`, `xhigh`, `max`; rejects spaces, leading dashes, and invalid efforts.
- `Launch` passes `--model` and `--effort` when set and leaves `Prepare` nil.
- `Command` invokes `agy -p <prompt> --output-format json --dangerously-skip-permissions --disable-slash-commands` and parses both `SUCCESS` and `ERROR` envelopes plus `AGY_ERROR:` fallback lines.
- `hc.go` recognizes `"agy"`, `"antigravity"`, and `"antigravity-cli"` in `harnessKinds`.
- `doctorcheck.AgyChecks` gates on profile usage, PATH presence, or commander config; checks `agy --version`, `herdr integration status` (`antigravity-cli`), and warns without failing on consumer OAuth vs `GEMINI_API_KEY` (`modelProvider: "gemini"`) or `AGY_ADC_AUTH=true`.
- `sentinel.OpenCodeInjector` wakes an idle or done registered `agy` commander via `herdr agent prompt` and skips while `working`, `blocked`, or when a live `vx sentinel await` is active.

## Live manual / isolated E2E checks

- [ ] Install `herdr integration install antigravity-cli` and confirm `vx doctor` reports `[ok] herdr integration for agy`.
- [ ] Dispatch a trivial scout with an `agy` profile inside an isolated temp project and temp `HOME`; verify Workspace Trust dismissal on a fresh camp worktree and scout report delivery.
- [ ] Verify tribunal one-shot `agy -p --output-format json` succeeds and rejects invalid models with exit code 1/3.
- [ ] Verify sentinel pushes a wake into an idle `agy` commander pane after a soldier settles, without typing while the commander is working.
