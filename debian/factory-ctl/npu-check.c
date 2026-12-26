/*
 * factory-ctl NPU 自检: 固定输入连续推理 N 次, 要求每次输出逐字节一致且非全零。
 * 用法:
 *   npu-check <model.rknn> [loops]
 *   npu-check <model.rknn> [--loops N] [--core-mask auto|core0|core1|core2|0_1|0_1_2|all|<bitmask>] [--cores N]
 *   注: <bitmask> 直接对应 rknn_core_mask 位掩码(0=auto, 1=core0, 2=core1, 3=core0+1, 4=core2, 7=core0+1+2)。
 * 结论一行写 stdout(成功为测量值, 失败为原因), 退出码 0 = 通过。
 *
 * 只用 rknn_init/query/set_core_mask/inputs_set/run/outputs_get 这几个跨版本稳定接口,
 * 不依赖 OpenCV(官方 rknn_common_test 要 cv::imread, rootfs 里没有)。
 */
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include "rknn_api.h"

static uint64_t fnv1a(uint64_t h, const uint8_t *p, size_t n)
{
	while (n--) {
		h ^= *p++;
		h *= 0x100000001b3ULL;
	}
	return h;
}

static double now_ms(void)
{
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec * 1000.0 + ts.tv_nsec / 1e6;
}

static int parse_positive_int(const char *arg, int *out)
{
	char *end = NULL;
	long val;
	if (!arg || !*arg)
		return -1;
	val = strtol(arg, &end, 10);
	if (!end || *end != '\0' || val <= 0 || val > 1000000)
		return -1;
	*out = (int)val;
	return 0;
}

static int parse_core_mask_arg(const char *arg, rknn_core_mask *out_mask, int *round_robin_cores)
{
	*out_mask = RKNN_NPU_CORE_AUTO;
	*round_robin_cores = 0;
	if (!arg || !*arg)
		return -1;
	if (strcmp(arg, "auto") == 0) {
		*out_mask = RKNN_NPU_CORE_AUTO;
		return 0;
	}
	if (strcmp(arg, "all") == 0) {
		*round_robin_cores = 3;
		return 0;
	}
	if (strcmp(arg, "core0") == 0) {
		*out_mask = RKNN_NPU_CORE_0;
		return 0;
	}
	if (strcmp(arg, "core1") == 0) {
		*out_mask = RKNN_NPU_CORE_1;
		return 0;
	}
	if (strcmp(arg, "core2") == 0) {
		*out_mask = RKNN_NPU_CORE_2;
		return 0;
	}
	if (strcmp(arg, "0_1") == 0) {
		*out_mask = RKNN_NPU_CORE_0_1;
		return 0;
	}
	if (strcmp(arg, "0_1_2") == 0) {
		*out_mask = RKNN_NPU_CORE_0_1_2;
		return 0;
	}
	char *end = NULL;
	long val = strtol(arg, &end, 0);
	if (end && *end == '\0' && val >= 0) {
		switch (val) {
		case 0:
			*out_mask = RKNN_NPU_CORE_AUTO;
			return 0;
		case 1:
			*out_mask = RKNN_NPU_CORE_0;
			return 0;
		case 2:
			*out_mask = RKNN_NPU_CORE_1;
			return 0;
		case 4:
			*out_mask = RKNN_NPU_CORE_2;
			return 0;
		case 3:
			*out_mask = RKNN_NPU_CORE_0_1;
			return 0;
		case 7:
			*out_mask = RKNN_NPU_CORE_0_1_2;
			return 0;
		default:
			return -1;
		}
	}
	return -1;
}

static int run_loops_on_ctx(rknn_context ctx, const rknn_input_output_num *io,
			    rknn_input *in, rknn_output *outs, int loops,
			    uint64_t *hash_out, double *total_ms_out, const char *tag)
{
	uint64_t first = 0;
	double total = 0;
	int i, j;

	for (i = 0; i < loops; i++) {
		uint64_t h = 0xcbf29ce484222325ULL;
		int nonzero = 0;
		double t0;

		if (rknn_inputs_set(ctx, 1, in) != RKNN_SUCC) {
			printf("%srun %d: set input failed\n", tag, i + 1);
			return -1;
		}
		t0 = now_ms();
		if (rknn_run(ctx, NULL) != RKNN_SUCC) {
			printf("%srun %d: inference failed\n", tag, i + 1);
			return -1;
		}
		total += now_ms() - t0;

		memset(outs, 0, io->n_output * sizeof(*outs));
		for (j = 0; j < (int)io->n_output; j++)
			outs[j].want_float = 0;
		if (rknn_outputs_get(ctx, io->n_output, outs, NULL) != RKNN_SUCC) {
			printf("%srun %d: get output failed\n", tag, i + 1);
			return -1;
		}
		for (j = 0; j < (int)io->n_output; j++) {
			const uint8_t *p = outs[j].buf;
			uint32_t k;

			h = fnv1a(h, p, outs[j].size);
			for (k = 0; k < outs[j].size && !nonzero; k++)
				nonzero = p[k] != 0;
		}
		rknn_outputs_release(ctx, io->n_output, outs);

		if (!nonzero) {
			printf("%srun %d: output all zero\n", tag, i + 1);
			return -1;
		}
		if (i == 0)
			first = h;
		else if (h != first) {
			printf("%srun %d: output differs from run 1\n", tag, i + 1);
			return -1;
		}
	}
	*hash_out = first;
	*total_ms_out = total;
	return 0;
}

int main(int argc, char **argv)
{
	rknn_context ctx = 0;
	rknn_input_output_num io;
	rknn_tensor_attr in_attr;
	rknn_input in;
	rknn_output *outs = NULL;
	uint8_t *model = NULL, *data = NULL;
	const char *model_path = NULL;
	int loops = 10;
	int use_core_mask = 0;
	rknn_core_mask core_mask = RKNN_NPU_CORE_AUTO;
	int round_robin_cores = 0;
	long size;
	int i, ret = 1;
	FILE *f;

	if (argc < 2) {
		printf("usage: %s <model.rknn> [loops] [--loops N] [--core-mask MASK] [--cores N]\n", argv[0]);
		return 2;
	}
	model_path = argv[1];

	for (i = 2; i < argc; i++) {
		if (strcmp(argv[i], "--loops") == 0 && i + 1 < argc) {
			if (parse_positive_int(argv[++i], &loops) != 0) {
				printf("invalid --loops (must be positive int): %s\n", argv[i]);
				return 2;
			}
		} else if (strcmp(argv[i], "--core-mask") == 0 && i + 1 < argc) {
			use_core_mask = 1;
			round_robin_cores = 0;
			if (parse_core_mask_arg(argv[++i], &core_mask, &round_robin_cores) != 0) {
				printf("invalid --core-mask: %s\n", argv[i]);
				return 2;
			}
		} else if (strcmp(argv[i], "--cores") == 0 && i + 1 < argc) {
			use_core_mask = 0;
			core_mask = RKNN_NPU_CORE_AUTO;
			if (parse_positive_int(argv[++i], &round_robin_cores) != 0 || round_robin_cores < 1 || round_robin_cores > 3) {
				printf("invalid --cores (1..3): %s\n", argv[i]);
				return 2;
			}
		} else if (argv[i][0] != '-' && i == 2) {
			if (parse_positive_int(argv[i], &loops) != 0) {
				printf("invalid loops (must be positive int): %s\n", argv[i]);
				return 2;
			}
		} else {
			printf("unknown argument: %s\n", argv[i]);
			return 2;
		}
	}

	f = fopen(model_path, "rb");
	if (!f) {
		printf("cannot open model %s\n", model_path);
		return 1;
	}
	fseek(f, 0, SEEK_END);
	size = ftell(f);
	fseek(f, 0, SEEK_SET);
	if (size <= 0) {
		printf("invalid model size\n");
		fclose(f);
		return 1;
	}
	model = malloc((size_t)size);
	if (!model || fread(model, 1, (size_t)size, f) != (size_t)size) {
		printf("failed to read model\n");
		fclose(f);
		free(model);
		return 1;
	}
	fclose(f);

	if (rknn_init(&ctx, model, (uint32_t)size, 0, NULL) != RKNN_SUCC) {
		printf("rknn_init failed (driver or runtime)\n");
		goto out;
	}
	if (rknn_query(ctx, RKNN_QUERY_IN_OUT_NUM, &io, sizeof(io)) != RKNN_SUCC || io.n_input != 1) {
		printf("query in/out num failed\n");
		goto out;
	}
	memset(&in_attr, 0, sizeof(in_attr));
	in_attr.index = 0;
	if (rknn_query(ctx, RKNN_QUERY_INPUT_ATTR, &in_attr, sizeof(in_attr)) != RKNN_SUCC) {
		printf("query input attr failed\n");
		goto out;
	}

	/* 确定性的伪图像: 每次运行完全相同, 输出也必须完全相同 */
	data = malloc(in_attr.n_elems);
	outs = calloc(io.n_output, sizeof(*outs));
	if (!data || !outs) {
		printf("out of memory\n");
		goto out;
	}
	for (i = 0; i < (int)in_attr.n_elems; i++)
		data[i] = (uint8_t)(i * 31 + (i >> 8));
	memset(&in, 0, sizeof(in));
	in.index = 0;
	in.type = RKNN_TENSOR_UINT8;
	in.fmt = RKNN_TENSOR_NHWC;
	in.size = in_attr.n_elems;
	in.buf = data;

	if (round_robin_cores > 1) {
		static const rknn_core_mask masks[3] = {
			RKNN_NPU_CORE_0,
			RKNN_NPU_CORE_1,
			RKNN_NPU_CORE_2,
		};
		uint64_t ref_hash = 0;
		double total_all = 0;
		int c;

		for (c = 0; c < round_robin_cores; c++) {
			char tag[24];
			uint64_t chash = 0;
			double cms = 0;
			int rc;

			snprintf(tag, sizeof(tag), "core%d ", c);
			rc = rknn_set_core_mask(ctx, masks[c]);
			if (rc != RKNN_SUCC) {
				printf("core%d: rknn_set_core_mask failed (rc=%d)\n", c, rc);
				goto out;
			}
			if (run_loops_on_ctx(ctx, &io, &in, outs, loops, &chash, &cms, tag) != 0)
				goto out;
			if (c == 0)
				ref_hash = chash;
			else if (chash != ref_hash) {
				printf("core%d: output hash %016llx differs from core0 %016llx\n",
				       c, (unsigned long long)chash, (unsigned long long)ref_hash);
				goto out;
			}
			total_all += cms;
		}
		printf("%d cores x %d runs identical, hash %016llx, avg %.1fms\n",
		       round_robin_cores, loops, (unsigned long long)ref_hash,
		       total_all / (double)(round_robin_cores * loops));
		ret = 0;
		goto out;
	}

	if (use_core_mask && core_mask != RKNN_NPU_CORE_AUTO) {
		int rc = rknn_set_core_mask(ctx, core_mask);
		if (rc != RKNN_SUCC) {
			printf("rknn_set_core_mask(%d) failed (rc=%d)\n", (int)core_mask, rc);
			goto out;
		}
	}

	{
		uint64_t hash = 0;
		double total = 0;
		if (run_loops_on_ctx(ctx, &io, &in, outs, loops, &hash, &total, "") != 0)
			goto out;
		if (use_core_mask && core_mask != RKNN_NPU_CORE_AUTO) {
			printf("%d runs identical (mask=%d), hash %016llx, avg %.1fms\n",
			       loops, (int)core_mask, (unsigned long long)hash, total / (double)loops);
		} else {
			printf("%d runs identical, hash %016llx, avg %.1fms\n",
			       loops, (unsigned long long)hash, total / (double)loops);
		}
		ret = 0;
	}
out:
	if (ctx)
		rknn_destroy(ctx);
	free(outs);
	free(data);
	free(model);
	return ret;
}
