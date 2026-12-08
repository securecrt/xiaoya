#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "sherpa-onnx/c-api/c-api.h"

static volatile sig_atomic_t g_stop = 0;

static void handle_sig(int sig) {
  (void)sig;
  g_stop = 1;
}

static void print_json_escaped(const char *s) {
  putchar('"');
  for (; s && *s; ++s) {
    unsigned char c = (unsigned char)*s;
    switch (c) {
      case '"':
        fputs("\\\"", stdout);
        break;
      case '\\':
        fputs("\\\\", stdout);
        break;
      case '\n':
        fputs("\\n", stdout);
        break;
      case '\r':
        fputs("\\r", stdout);
        break;
      case '\t':
        fputs("\\t", stdout);
        break;
      default:
        if (c < 0x20) {
          printf("\\u%04x", c);
        } else {
          putchar(c);
        }
    }
  }
  putchar('"');
}

static void join_path(char *dst, size_t cap, const char *dir, const char *file) {
  size_t n = strlen(dir);
  if (n > 0 && dir[n - 1] == '/') {
    snprintf(dst, cap, "%s%s", dir, file);
  } else {
    snprintf(dst, cap, "%s/%s", dir, file);
  }
}

int main(int argc, char **argv) {
  const char *model_dir = "/data/kws";
  const char *keywords_file = "/tmp/xiaoya-keywords.txt";
  float score = 1.5f;
  float threshold = 0.25f;
  int32_t threads = 2;

  for (int i = 1; i < argc; ++i) {
    if (strcmp(argv[i], "--model-dir") == 0 && i + 1 < argc) {
      model_dir = argv[++i];
    } else if (strcmp(argv[i], "--keywords-file") == 0 && i + 1 < argc) {
      keywords_file = argv[++i];
    } else if (strcmp(argv[i], "--score") == 0 && i + 1 < argc) {
      score = strtof(argv[++i], NULL);
    } else if (strcmp(argv[i], "--threshold") == 0 && i + 1 < argc) {
      threshold = strtof(argv[++i], NULL);
    } else if (strcmp(argv[i], "--threads") == 0 && i + 1 < argc) {
      threads = atoi(argv[++i]);
      if (threads < 1) threads = 1;
      if (threads > 4) threads = 4;
    }
  }

  signal(SIGINT, handle_sig);
  signal(SIGTERM, handle_sig);

  char encoder_path[512];
  char decoder_path[512];
  char joiner_path[512];
  char tokens_path[512];
  join_path(encoder_path, sizeof(encoder_path), model_dir,
            "encoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx");
  join_path(decoder_path, sizeof(decoder_path), model_dir,
            "decoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx");
  join_path(joiner_path, sizeof(joiner_path), model_dir,
            "joiner-epoch-12-avg-2-chunk-16-left-64.int8.onnx");
  join_path(tokens_path, sizeof(tokens_path), model_dir, "tokens.txt");

  SherpaOnnxKeywordSpotterConfig cfg;
  memset(&cfg, 0, sizeof(cfg));
  cfg.feat_config.sample_rate = 16000;
  cfg.feat_config.feature_dim = 80;

  cfg.model_config.transducer.encoder = encoder_path;
  cfg.model_config.transducer.decoder = decoder_path;
  cfg.model_config.transducer.joiner = joiner_path;
  cfg.model_config.tokens = tokens_path;
  cfg.model_config.provider = "cpu";
  cfg.model_config.num_threads = threads;

  cfg.max_active_paths = 4;
  cfg.num_trailing_blanks = 1;
  cfg.keywords_score = score;
  cfg.keywords_threshold = threshold;
  cfg.keywords_file = keywords_file;

  const SherpaOnnxKeywordSpotter *kws = SherpaOnnxCreateKeywordSpotter(&cfg);
  if (!kws) {
    fprintf(stderr, "Failed to create SherpaOnnxKeywordSpotter\n");
    return 1;
  }

  const SherpaOnnxOnlineStream *stream = SherpaOnnxCreateKeywordStream(kws);
  if (!stream) {
    fprintf(stderr, "Failed to create SherpaOnnxOnlineStream\n");
    SherpaOnnxDestroyKeywordSpotter(kws);
    return 1;
  }

  printf("{\"ready\":true}\n");
  fflush(stdout);

  int16_t pcm[512];
  float samples[512];
  while (!g_stop) {
    size_t n = fread(pcm, sizeof(int16_t), 512, stdin);
    if (n == 0) {
      break;
    }
    for (size_t i = 0; i < n; ++i) {
      samples[i] = (float)pcm[i] / 32768.0f;
    }
    SherpaOnnxOnlineStreamAcceptWaveform(stream, 16000, samples, (int32_t)n);
    while (SherpaOnnxIsKeywordStreamReady(kws, stream)) {
      SherpaOnnxDecodeKeywordStream(kws, stream);
      const SherpaOnnxKeywordResult *r = SherpaOnnxGetKeywordResult(kws, stream);
      if (r && r->keyword && r->keyword[0] != '\0') {
        fputs("{\"keyword\":", stdout);
        print_json_escaped(r->keyword);
        fputs("}\n", stdout);
        fflush(stdout);
        SherpaOnnxResetKeywordStream(kws, stream);
      }
      if (r) {
        SherpaOnnxDestroyKeywordResult(r);
      }
    }
  }

  SherpaOnnxDestroyOnlineStream(stream);
  SherpaOnnxDestroyKeywordSpotter(kws);
  return 0;
}
