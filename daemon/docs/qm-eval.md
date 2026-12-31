# qm-eval

Runs `qm-eval-0` ([SPEC](../../SPEC.md) §12) on a quantised model and on its
full-precision reference, and compares the two. It is a maintainer tool; the
app does not use it.

## Data

The data files are not in the repository. All are JSON Lines.

| Flag | One line holds | Items by default |
|---|---|---|
| `-mmlu` | `question`, four `choices`, `answer` (0 to 3) | 500 |
| `-gsm8k` | `question`, `answer` ending in `#### number` | 200 |
| `-ifeval` | `prompt`, `instruction_id_list`, `kwargs` | all |
| `-text` | plain text for perplexity, at least twice the context in tokens | all |

A limit picks items by a hash of each line, so every machine picks the same
ones. The report records each file's SHA-256.

## Running

Start `llama-server` with one model, then:

```bash
qm-eval run -model qwen3-8b-q4km -url http://127.0.0.1:8080 \
  -mmlu mmlu.jsonl -gsm8k gsm8k.jsonl -ifeval ifeval.jsonl \
  -perplexity-bin llama-perplexity -gguf model-q4km.gguf -text text.txt \
  -out q4km.json
```

Do the same for the reference, then:

```bash
qm-eval compare -ref reference.json -model q4km.json
```

Replies are greedy. A server error stops the run; the report keeps the tasks that
finished.

## Score

The score is the mean of the MMLU, GSM8K and IFEval accuracies. Perplexity is
reported beside it as a ratio to the reference and does not change the score.
Up to 3 points below the reference passes, more than 10 fails, and between the
two is "over target". `compare` prints the values for `qm-tile`'s quality flags.

## Differences from the published benchmarks

The figures compare two models under this tool only.

- MMLU and GSM8K are asked zero-shot through the model's chat template.
- IFEval is prompt-level strict accuracy. Prompts that need language
  detection or a sentence or word tokenizer are skipped and counted:
  response language, sentence count, English case, and capital word frequency,
  and any other instruction the tool does not know.
