# Contributing

Thanks for helping with m17 and m17-gateway. Bug reports, feature requests and pull requests are all welcome.

## Issues first, or with your PR

The most useful thing you can send is a clear description of what should change and why. A good description usually lets me fix the problem even without a patch, and it's what I look at first when a pull request comes in.

For problems, the [problem report form](https://github.com/jancona/m17/issues/new?template=bug_report.yml) asks for all of this. Whether you open an issue or a pull request, please include:

- **What you did, what you expected, and what happened instead.**
- **Your hardware:** the Raspberry Pi model, the modem (CC1200 HAT, SX1255, MMDVM_HS or another MMDVM board) and its firmware version, and the radio on the other end with its firmware.
- **Versions:** `dpkg-query -W m17-gateway`, or the commit you built from.
- **Logs:** set `Level = DEBUG` in the `[Log]` section of `/etc/m17-gateway.ini`, reproduce the problem, and include the output of `journalctl -u m17-gateway`, covering a little before and after.
- **Your configuration:** the relevant sections of `m17-gateway.ini`, minus anything private.
- **Steps to reproduce**, as exactly as you can.
- **Links to the relevant code**, and a sketch of the fix if you have one.

There's no such thing as too much detail. Many problems here depend on hardware I don't have, such as a particular card order or modem revision, so your setup is often the only place the problem can be seen.

## Pull requests

I treat a pull request as a detailed proposal. I may merge it as it is, add commits to it, or write the change myself from your description and close the PR. When your report or code leads to a change, you'll get credit in the commit.

What helps a pull request along:

- **Say how you tested it.** Unit tests, and whether you tried it on air, with which hardware. "Not yet tested on hardware" is fine; just say so.
- **Keep it to one change.** Separate fixes are easier to review and test as separate PRs.
- **Make the logic testable without hardware** where you can. For example, ALSA device selection is a plain function over a list of devices, so its rules have table-driven tests.
- **Run `gofmt`, `go vet` and `go test ./...`.**
- **Log at the right level.** [docs/logging.md](docs/logging.md) says what each level is for, and what not to log at DEBUG.
- **Update the sample config and docs** when behavior or settings change.

## Using AI tools

AI tools are welcome here; I use them on this project too. But I have to maintain what gets merged, and AI-written code and tests can look convincing while sharing the same wrong assumption. So, for issues and pull requests alike:

- **Say that you used AI, and for what.** One line is enough, such as "Claude wrote the code and tests; I reviewed them and tried it on my hotspot."
- **Understand what you send.** Read it before you submit it, and be ready to explain why it works and answer review questions yourself. If you've found a problem but can't judge the fix, send the issue without a patch. That's just as useful.
- **Separate what you checked from what you assumed.** Say what you saw happen, on which hardware and with which reflector software, and what the AI inferred from reading code. A test against a fake reflector or modem only shows that the code matches the fake.
- **Submit it yourself.** Please don't let an agent open issues or pull requests, or reply to reviews, without you reading them first. Check for an existing report too, so there's one per problem.

I may close AI-generated submissions that nobody seems to have checked.

## Protocol changes

This repository implements the [M17 specification](https://spec.m17project.org/). Changes to framing, addressing or M17_inet should follow the spec, and the issue or PR should cite the section involved. If the spec itself is unclear or wrong, raise it with the M17 Project as well.

## Questions

For questions and general discussion, find N1ADJ on the [M17 Project Discord](https://discord.gg/4brEP8wwVp).
