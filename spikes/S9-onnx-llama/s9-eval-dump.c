/* s9-eval-dump: dump ggml tensors by name via the eval callback (S9).
 * Usage: s9-eval-dump -m model.gguf -t TOKEN [-match l_out]
 */
#include "llama.h"
#include "ggml.h"
#include "ggml-impl.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *g_match = "l_out";
static FILE *g_out;

static bool cb_eval(struct ggml_tensor *t, bool ask, void *user_data) {
    (void)user_data;
    if (ask) return true;
    if (!t || !t->name[0]) return true;
    if (!strstr(t->name, g_match)) return true;
    if (ggml_is_contiguous(t) && t->type == GGML_TYPE_F32) {
        int64_t n = ggml_nelements(t);
        if (n > 0 && n <= 4096) {
            fprintf(g_out, "%s", t->name);
            const float *d = (const float *)t->data;
            for (int64_t i = 0; i < n; i++) fprintf(g_out, " %.6f", d[i]);
            fprintf(g_out, "\n");
        }
    }
    return true;
}

int main(int argc, char **argv) {
    const char *model_path = NULL;
    int token = 9707;
    const char *match = "l_out";
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "-m") && i+1 < argc) model_path = argv[++i];
        else if (!strcmp(argv[i], "-t") && i+1 < argc) token = atoi(argv[++i]);
        else if (!strcmp(argv[i], "-match") && i+1 < argc) match = argv[++i];
    }
    g_match = match;
    g_out = stdout;
    if (!model_path) { fprintf(stderr, "usage: s9-eval-dump -m model.gguf [-t tok] [-match name]\n"); return 2; }

    struct llama_model_params mparams = llama_model_default_params();
    mparams.n_gpu_layers = 0;
    struct llama_model *model = llama_model_load_from_file(model_path, mparams);
    if (!model) { fprintf(stderr, "load failed\n"); return 1; }

    struct llama_context_params cparams = llama_context_default_params();
    cparams.n_ctx = 512;
    cparams.n_batch = 512;
    cparams.embeddings = true;
    cparams.pooling_type = LLAMA_POOLING_TYPE_NONE;
    cparams.cb_eval = cb_eval;
    struct llama_context *ctx = llama_init_from_model(model, cparams);
    if (!ctx) { fprintf(stderr, "ctx failed\n"); return 1; }

    struct llama_batch batch = llama_batch_get_one(&token, 1);
    if (llama_decode(ctx, batch) != 0) { fprintf(stderr, "decode failed\n"); return 1; }
    return 0;
}
