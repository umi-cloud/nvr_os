/*
 * nvr-tee-seal: 调用 Rockchip OP-TEE librk_tee_service.so (4367fd45-4469-42a6-925d-3857b952704a.ta)
 * 进行芯片硬件唯一密钥（HUK）数据密封与解封的极简工具。
 *
 * 用法（数据走 stdin/stdout，严禁走命令行参数或日志）：
 *   nvr-tee-seal seal   < plain.bin  > sealed.bin
 *   nvr-tee-seal unseal < sealed.bin > plain.bin
 *
 * 编译（arm64 板端，无需额外头文件，运行期 dlopen librk_tee_service.so）：
 *   aarch64-linux-gnu-gcc -O2 -Wall -Wextra -o nvr-tee-seal tools/nvr-tee-seal/main.c -ldl
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <unistd.h>

#define MIN_PAYLOAD_BYTES 16
#define MAX_PAYLOAD_BYTES (64 * 1024)

typedef int (*rk_crypt_fn)(unsigned char *in, unsigned int in_len,
                           unsigned char *out, unsigned int *out_len);

static void wipe_buf(void *ptr, size_t len) {
    if (!ptr || len == 0) return;
    explicit_bzero(ptr, len);
}

static int read_all_stdin(unsigned char *buf, size_t max_len, size_t *out_len) {
    size_t total = 0;
    while (total < max_len) {
        ssize_t n = read(STDIN_FILENO, buf + total, max_len - total);
        if (n < 0) {
            if (errno == EINTR) continue;
            perror("read stdin");
            return -1;
        }
        if (n == 0) break;
        total += (size_t)n;
    }
    /* 若 stdin 还有剩余字节说明超过上限 */
    unsigned char extra = 0;
    if (total == max_len) {
        ssize_t n;
        do {
            n = read(STDIN_FILENO, &extra, 1);
        } while (n < 0 && errno == EINTR);
        if (n > 0) {
            fprintf(stderr, "nvr-tee-seal: input exceeds %zu bytes\n", max_len);
            return -1;
        }
    }
    if (total < MIN_PAYLOAD_BYTES) {
        fprintf(stderr, "nvr-tee-seal: input length %zu < %d bytes (AES-CTS minimum)\n", total, MIN_PAYLOAD_BYTES);
        return -1;
    }
    *out_len = total;
    return 0;
}

static int write_all_stdout(const unsigned char *buf, size_t len) {
    size_t written = 0;
    while (written < len) {
        ssize_t n = write(STDOUT_FILENO, buf + written, len - written);
        if (n < 0) {
            if (errno == EINTR) continue;
            perror("write stdout");
            return -1;
        }
        if (n == 0) {
            fprintf(stderr, "nvr-tee-seal: short write\n");
            return -1;
        }
        written += (size_t)n;
    }
    return 0;
}

int main(int argc, char **argv) {
    (void)prctl(PR_SET_DUMPABLE, 0, 0, 0, 0);
    if (argc != 2 || (strcmp(argv[1], "seal") != 0 && strcmp(argv[1], "unseal") != 0)) {
        fprintf(stderr, "usage: nvr-tee-seal <seal|unseal>\n");
        return 2;
    }
    int is_seal = (strcmp(argv[1], "seal") == 0);

    void *handle = dlopen("librk_tee_service.so", RTLD_NOW);
    if (!handle) {
        handle = dlopen("/usr/lib/aarch64-linux-gnu/librk_tee_service.so", RTLD_NOW);
    }
    if (!handle) {
        fprintf(stderr, "nvr-tee-seal: dlopen librk_tee_service.so failed: %s\n", dlerror());
        return 1;
    }

    const char *sym = is_seal ? "rk_encrypt_data" : "rk_decrypt_data";
    rk_crypt_fn fn = (rk_crypt_fn)dlsym(handle, sym);
    if (!fn) {
        fprintf(stderr, "nvr-tee-seal: dlsym %s failed: %s\n", sym, dlerror());
        dlclose(handle);
        return 1;
    }

    unsigned char *in_buf = (unsigned char *)malloc(MAX_PAYLOAD_BYTES);
    unsigned char *out_buf = (unsigned char *)malloc(MAX_PAYLOAD_BYTES + 256);
    if (!in_buf || !out_buf) {
        fprintf(stderr, "nvr-tee-seal: out of memory\n");
        free(in_buf);
        free(out_buf);
        dlclose(handle);
        return 1;
    }

    int rc = 1;
    size_t in_len = 0;
    if (read_all_stdin(in_buf, MAX_PAYLOAD_BYTES, &in_len) == 0) {
        unsigned int out_len = (unsigned int)(MAX_PAYLOAD_BYTES + 256);
        int ret = fn(in_buf, (unsigned int)in_len, out_buf, &out_len);
        if (ret != 0) {
            fprintf(stderr, "nvr-tee-seal: %s returned %d\n", sym, ret);
        } else if (out_len == 0 || out_len > MAX_PAYLOAD_BYTES + 256) {
            fprintf(stderr, "nvr-tee-seal: invalid output length %u\n", out_len);
        } else if (write_all_stdout(out_buf, (size_t)out_len) == 0) {
            rc = 0;
        }
    }

    wipe_buf(in_buf, MAX_PAYLOAD_BYTES);
    wipe_buf(out_buf, MAX_PAYLOAD_BYTES + 256);
    free(in_buf);
    free(out_buf);
    dlclose(handle);
    return rc;
}
