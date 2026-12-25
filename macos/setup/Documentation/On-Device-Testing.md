# Testing on-device models (LLMTUIiOS)

How to repeat the checks that need a real model, and what has been checked
so far. Nothing here runs in CI, and no test downloads a model.

## What has been checked

Last run on 2026-12-24 with Xcode 27.3. Simulators run iOS 27.0.

| Route | Tests without a model | Real model, Simulator | Real model, physical device |
|---|---|---|---|
| Apple's system model | Passed | **Passed** on iPhone Air: answer, recall, separate chats, trimming, reply limit, Czech, Stop. In a freshly cloned simulator the model was still "being prepared" and did not run | Not run |
| Direct MLX (Bonsai, LFM3, Qwen3.5) | Passed; token IDs of all three match the official tokenizers | Not possible: MLX needs a real GPU | By hand on an iPhone 16 Pro (iOS 27.3.1, Debug build): all three were downloaded, answered, unloaded and could be deleted. Unloading was measured there with Qwen3.5 over eight rounds: 1,059 MB of MLX memory while loaded and 0 MB after every unload; the whole app went from 57 MB before the first load to between 178 and 368 MB after an unload, without steady growth. The rest of the test suite has not been run |
| MLX behind iOS 27 sessions | Only that it cannot take the recommended sampler | Not possible, as above | Not run |
| llama.cpp (GGUF) | Builds for devices; its tests have not been run | Not possible: the framework has no Simulator library | Not run |
| Servers (Ollama, LM Studio, OpenAI-compatible) | Passed, with scripted servers | Not run in this round | Not run in this round |

No speed, memory, heat or battery figure has been measured. Tests that need
a real model or server are skipped unless their variable is set.

"Not run" is not a pass. Until the device rows are filled in, downloaded
models stay behind the **Downloaded Models (Experimental)** switch, their
catalog entries have an empty `testedProfiles`, and no engine is
recommended for any device.

## Prepare a device

1. Set up signing locally (see the README). Installing on a phone needs its
   owner's consent.
2. Run the app once. In **Providers › Manage Models**, turn on **Downloaded
   Models** and install the model:

   | Build | Model | Download |
   |---|---|---|
   | `LLMTUIiOS` | Ternary Bonsai 2 2B, MLX 2-bit | 1,213,238,691 bytes from `prism-ml/Ternary-Bonsai-2-2B-mlx-2bit` |
   | `LLMTUIiOS` | LFM3 1.7B, MLX 4-bit | 991,019,681 bytes from `LiquidAI/LFM3-1.7B-MLX-4bit` |
   | `LLMTUIiOS` | Qwen3.5 2B, MLX 4-bit | 1,742,273,135 bytes from `mlx-community/Qwen3.5-2B-4bit` |
   | `LLMTUIiOSGGUF` | Ternary Bonsai 2 2B, Q2_0 | 546,689,504 bytes from `prism-ml/Ternary-Bonsai-2-2B-gguf` |

   All come from huggingface.co. **Import from Files** works too. The two
   builds have separate storage.
3. The tests run inside the app and use the model you installed.

## Real-model tests

They check a one-word answer, recall over two turns, that a new chat does
not see the old one, trimming near the context limit, the reply limit,
Czech, and that Stop drains within 3 seconds.

```bash
export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
TEST_RUNNER_LLMTUI_IOS_LOCAL_MLX=1 \
  xcodebuild -project macos/setup/LLMTUIGUI.xcodeproj -scheme LLMTUIiOS \
  -destination 'platform=iOS,id=<device UDID>' \
  -only-testing:LLMTUIiOSTests/LiveLocalModelTests test
```

| Variable (add the `TEST_RUNNER_` prefix) | Runs | Needs |
|---|---|---|
| `LLMTUI_IOS_LOCAL_APPLE=1` | Apple's system model | iOS 26 with Apple Intelligence on |
| `LLMTUI_IOS_LOCAL_MLX=1` | Direct MLX | A device with the MLX pack installed |
| `LLMTUI_IOS_LOCAL_MEMORY=1` | Eight rounds of load, answer, unload; fails if the memory is not given back | A device with the MLX pack installed |
| `LLMTUI_IOS_LOCAL_BRIDGE=1` | MLX behind iOS 27's session API | As above, iOS 27. Run it alone: it holds its own copy of the weights |
| `LLMTUI_IOS_LOCAL_GGUF=1` | llama.cpp | Scheme `LLMTUIiOSGGUF`, `-only-testing:LLMTUIiOSGGUFTests/LiveLocalModelTests`, a device with the Q2_0 file installed |
| `LLMTUI_IOS_LOCAL_MODEL=<catalog ID>` | Picks the model for the MLX runs and timings | Without it, the first catalog entry (Bonsai) is used |
| `LLMTUI_IOS_LOCAL_TOKENIZER=<folder>` | Token IDs of seven prompts per MLX model against its official tokenizer | Only the small tokenizer and config files, one subfolder per catalog ID; works in the Simulator |

An `unsupportedLanguage` answer to the Czech prompt from Apple's model is a
limit of that model, and the test accepts it.

If an answer is wrong, run the tokenizer test first. Matching IDs rule out
the template and tokenizer.

**Offline cold start.** Turn on Airplane Mode with Wi-Fi off, force-quit the
app, open it and send a message in an on-device chat. It must answer.

## Performance

`LocalPerformanceTests` measures 3 loads, 5 short and 5 roughly
1,000-token replies, and 10 start/stop cycles. It ends early above the
*fair* thermal state and attaches `on-device-performance.json` with every
sample, the median and the worst case.

```bash
TEST_RUNNER_LLMTUI_IOS_LOCAL_PERF=mlx \
  xcodebuild -project macos/setup/LLMTUIGUI.xcodeproj -scheme LLMTUIiOS \
  SWIFT_OPTIMIZATION_LEVEL=-O GCC_OPTIMIZATION_LEVEL=3 \
  -destination 'platform=iOS,id=<device UDID>' \
  -only-testing:LLMTUIiOSTests/LocalPerformanceTests test
```

The tests need Debug-only helpers, so this is the Debug configuration with
optimization turned on, not a Release build.

Use `apple` for Apple's model, and `gguf` with the GGUF scheme and test
target.

For a fair comparison:

- Same phone, iOS build, brightness and room; battery at 50-80 %, unplugged,
  Low Power Mode off, thermal state nominal at the start.
- Let the phone cool for at least 10 minutes between runs, and alternate
  which engine goes first.
- Compare MLX with GGUF only. Apple's is a different model.
- Never compare Simulator numbers with a device.

How to read the numbers:

- Times start at the call into the runtime and include loading.
- "cold-load" is a new load in the same process, so iOS may still have the
  file cached. For a true cold launch, force-quit and time the first reply
  with Instruments, three times.
- A missing value means it was not measured. Tokens are counted by the
  engine's tokenizer, never from the number of updates.
- `peakFootprintBytes` is the footprint when the reply ended, not the true
  peak. Take the peak from Instruments.

Not covered by the test, to be done in Instruments (Power Profiler, Allocations,
Time Profiler, Hangs, Network; signposts are in the category `on-device`):

- energy for the same workload, peak memory while loading and generating;
- that GPU work stops after the app goes to the background;
- UI hitches while streaming;
- no network connections during an on-device chat;
- launch time and idle footprint for someone who only uses servers, compared
  with the build before on-device models.

Targets: Stop shows within 100 ms, decoding drains within 1 s, and memory
after unloading does not rise from run to run. Report loading and prompt
processing cancellation separately; they can take longer. Do not heat a
phone on purpose: the unit tests inject the hot states.

## Recording a result

Add the device, iOS build, app commit and medians to the table above. When a
model has passed the offline, cancellation and memory checks on a device
class, add that class to `testedProfiles` in `LocalModelCatalog.json` and set
`requiredHeadroomBytes` from the measured peak plus a margin. Choose between
engines by correctness first, then energy and memory headroom, then speed.
