/* s9-layer-dump: dump per-layer input embeddings and final hidden for one
 * token or a comma-separated token sequence so a Go forward can be compared
 * against llama.cpp (S9 / E1 multi-token).
 *
 * Single token:   s9-layer-dump -m model.gguf -t 9707
 *   prints L0..L{n-1} and FINAL (same as before).
 * Multi token:     s9-layer-dump -m model.gguf -t 9707,198,9
 *   prints FINAL@0 .. FINAL@{n-1} (one post-norm hidden per token).
 */
#include "llama.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define MAX_SEQ 256

static void dump_vec(const char *name, const float *v, int n) {
    printf("%s", name);
    for (int i = 0; i < n; i++) {
        printf(" %.6f", v[i]);
    }
    printf("\n");
}

static int parse_tokens(const char *s, int *out, int max) {
    int n = 0;
    const char *p = s;
    while (*p && n < max) {
        char *end = NULL;
        long v = strtol(p, &end, 10);
        if (end == p) break;
        out[n++] = (int)v;
        p = end;
        if (*p == ',') p++;
        else break;
    }
    return n;
}

int main(int argc, char **argv) {
    const char *model_path = NULL;
    const char *token_arg = "9707";
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "-m") && i + 1 < argc) model_path = argv[++i];
        else if (!strcmp(argv[i], "-t") && i + 1 < argc) token_arg = argv[++i];
    }
    if (!model_path) {
        fprintf(stderr, "usage: s9-layer-dump -m model.gguf [-t token|tok,tok,...]\n");
        return 2;
    }

    int tokens[MAX_SEQ];
    int n_tokens = parse_tokens(token_arg, tokens, MAX_SEQ);
    if (n_tokens <= 0) {
        fprintf(stderr, "no tokens in %s\n", token_arg);
        return 2;
    }

    struct llama_model_params mparams = llama_model_default_params();
    mparams.n_gpu_layers = 0;
    struct llama_model *model = llama_model_load_from_file(model_path, mparams);
    if (!model) {
        fprintf(stderr, "failed to load model\n");
        return 1;
    }
    struct llama_context_params cparams = llama_context_default_params();
    cparams.n_ctx = 512;
    cparams.n_batch = 512;
    cparams.embeddings = true;
    cparams.pooling_type = LLAMA_POOLING_TYPE_NONE;
    struct llama_context *ctx = llama_init_from_model(model, cparams);
    if (!ctx) {
        fprintf(stderr, "failed to create context\n");
        return 1;
    }

    const int n_embd = llama_model_n_embd(model);
    const int n_layer = llama_model_n_layer(model);
    fprintf(stderr, "n_embd=%d n_layer=%d n_tokens=%d\n", n_embd, n_layer, n_tokens);

    for (uint32_t l = 0; l < (uint32_t)n_layer; l++) {
        llama_set_embeddings_layer_inp(ctx, l, true);
    }

    struct llama_batch batch = llama_batch_get_one(tokens, n_tokens);
    if (llama_decode(ctx, batch) != 0) {
        fprintf(stderr, "decode failed\n");
        return 1;
    }

    if (n_tokens == 1) {
        /* Backward-compatible single-token dump (E1). */
        for (uint32_t l = 0; l < (uint32_t)n_layer; l++) {
            float *e = llama_get_embeddings_layer_inp(ctx, l);
            if (!e) {
                fprintf(stderr, "no layer %u input\n", l);
                continue;
            }
            char name[32];
            snprintf(name, sizeof(name), "L%u", l);
            dump_vec(name, e, n_embd);
        }
        float *fin = llama_get_embeddings_ith(ctx, 0);
        if (fin) {
            dump_vec("FINAL", fin, n_embd);
        }
        return 0;
    }

    /* Multi-token: one FINAL@i per token (pooling none → per-token hidden). */
    for (int i = 0; i < n_tokens; i++) {
        float *fin = llama_get_embeddings_ith(ctx, i);
        if (!fin) {
            fprintf(stderr, "no FINAL for token index %d\n", i);
            continue;
        }
        char name[32];
        snprintf(name, sizeof(name), "FINAL@%d", i);
        dump_vec(name, fin, n_embd);
    }
    return 0;
}
