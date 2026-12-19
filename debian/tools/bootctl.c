/*
 * bootctl: 读写 Rockchip misc 分区 2048 字节偏移处的 AvbABData(32 字节)，
 * 同时作为 RAUC bootloader=custom 后端(get-primary / set-primary / get-state / set-state)。
 *
 * 与 u-boot/lib/avb/rk_avb_user/rk_ab_ops_user.c 保持逐字节一致：
 *   - magic: "\0AB0" (4B), version_major=1, version_minor=0
 *   - crc32: 标准 IEEE CRC32(前 28 字节)，大端序存储
 */
#define _GNU_SOURCE
#include <endian.h>
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define MISC_DEFAULT_PATH "/dev/disk/by-partlabel/misc"
#define AB_MISC_OFFSET 2048
#define AVB_AB_MAGIC "\0AB0"
#define AVB_AB_MAGIC_LEN 4
#define AVB_AB_MAJOR_VERSION 1
#define AVB_AB_MINOR_VERSION 0
#define AVB_AB_MAX_PRIORITY 15
/* Rockchip U-Boot 在 board_late_init 先扣 tries_remaining 再由 boot_fit 读 misc 选槽，设 4 才能保证新槽实际尝试 3 次、第 4 次自动回滚 */
#define AVB_AB_DEFAULT_TRIES 4

typedef struct __attribute__((packed)) {
    uint8_t priority;
    uint8_t tries_remaining;
    uint8_t successful_boot;
    uint8_t reserved[1];
} AvbABSlotData;

typedef struct __attribute__((packed)) {
    uint8_t magic[AVB_AB_MAGIC_LEN];
    uint8_t version_major;
    uint8_t version_minor;
    uint8_t reserved1[2];
    AvbABSlotData slots[2];
    uint8_t last_boot;
    uint8_t reserved2[11];
    uint32_t crc32_be;
} AvbABData;

_Static_assert(sizeof(AvbABData) == 32, "AvbABData must be 32 bytes");

static uint32_t crc32_ieee(const uint8_t *data, size_t len) {
    uint32_t crc = 0xFFFFFFFFu;
    for (size_t i = 0; i < len; i++) {
        crc ^= data[i];
        for (int b = 0; b < 8; b++) {
            crc = (crc >> 1) ^ (0xEDB88320u & (uint32_t)(-(int32_t)(crc & 1u)));
        }
    }
    return ~crc;
}

static const char *misc_path(void) {
    const char *env = getenv("BOOTCTL_MISC");
    return (env && env[0] != '\0') ? env : MISC_DEFAULT_PATH;
}

static int parse_slot(const char *s) {
    if (!s) return -1;
    if (strcmp(s, "A") == 0 || strcmp(s, "a") == 0 || strcmp(s, "_a") == 0) return 0;
    if (strcmp(s, "B") == 0 || strcmp(s, "b") == 0 || strcmp(s, "_b") == 0) return 1;
    return -1;
}

static int slot_bootable(const AvbABSlotData *s) {
    return s->priority > 0 && (s->successful_boot != 0 || s->tries_remaining > 0);
}

static int slot_confirmed(const AvbABSlotData *s) {
    return s->priority > 0 && s->successful_boot != 0;
}

static void ab_init_default(AvbABData *d) {
    memset(d, 0, sizeof(*d));
    memcpy(d->magic, AVB_AB_MAGIC, AVB_AB_MAGIC_LEN);
    d->version_major = AVB_AB_MAJOR_VERSION;
    d->version_minor = AVB_AB_MINOR_VERSION;
    d->slots[0].priority = AVB_AB_MAX_PRIORITY;
    /* successful_boot=1 时 tries_remaining 须为 0，符合 AVB A/B 规范（避免触发 U-Boot spl_ab.c 非法态归一化） */
    d->slots[0].tries_remaining = 0;
    d->slots[0].successful_boot = 1;
    d->slots[1].priority = AVB_AB_MAX_PRIORITY - 1;
    d->slots[1].tries_remaining = AVB_AB_DEFAULT_TRIES;
    d->slots[1].successful_boot = 0;
    d->last_boot = 0;
}

static int ab_verify(const AvbABData *d) {
    if (memcmp(d->magic, AVB_AB_MAGIC, AVB_AB_MAGIC_LEN) != 0) return 0;
    if (d->version_major > AVB_AB_MAJOR_VERSION) return 0;
    uint32_t want = crc32_ieee((const uint8_t *)d, sizeof(*d) - sizeof(uint32_t));
    return be32toh(d->crc32_be) == want;
}

static int ab_read(AvbABData *out, int *was_valid) {
    int fd = open(misc_path(), O_RDONLY);
    if (fd < 0) {
        fprintf(stderr, "bootctl: open %s failed: %s\n", misc_path(), strerror(errno));
        return -1;
    }
    ssize_t n = pread(fd, out, sizeof(*out), AB_MISC_OFFSET);
    close(fd);
    if (n != (ssize_t)sizeof(*out)) {
        fprintf(stderr, "bootctl: pread %s failed\n", misc_path());
        return -1;
    }
    if (ab_verify(out)) {
        if (was_valid) *was_valid = 1;
    } else {
        if (was_valid) *was_valid = 0;
        ab_init_default(out);
    }
    return 0;
}

static int ab_write(AvbABData *d) {
    memcpy(d->magic, AVB_AB_MAGIC, AVB_AB_MAGIC_LEN);
    d->version_major = AVB_AB_MAJOR_VERSION;
    d->version_minor = AVB_AB_MINOR_VERSION;
    d->crc32_be = htobe32(crc32_ieee((const uint8_t *)d, sizeof(*d) - sizeof(uint32_t)));

    int fd = open(misc_path(), O_RDWR);
    if (fd < 0) {
        fprintf(stderr, "bootctl: open %s for write failed: %s\n", misc_path(), strerror(errno));
        return -1;
    }
    ssize_t n = pwrite(fd, d, sizeof(*d), AB_MISC_OFFSET);
    int sync_rc = fsync(fd);
    close(fd);
    if (n != (ssize_t)sizeof(*d) || sync_rc != 0) {
        fprintf(stderr, "bootctl: pwrite/fsync %s failed: %s\n", misc_path(), strerror(errno));
        return -1;
    }
    return 0;
}

static int cmd_get_primary(void) {
    AvbABData d;
    if (ab_read(&d, NULL) != 0) return 1;
    int a_ok = slot_bootable(&d.slots[0]);
    int b_ok = slot_bootable(&d.slots[1]);
    if (a_ok && b_ok) {
        puts(d.slots[1].priority > d.slots[0].priority ? "B" : "A");
        return 0;
    }
    if (a_ok) { puts("A"); return 0; }
    if (b_ok) { puts("B"); return 0; }
    fprintf(stderr, "bootctl: no bootable slot\n");
    return 1;
}

static int cmd_set_primary(const char *slot_arg) {
    int idx = parse_slot(slot_arg);
    if (idx < 0) {
        fprintf(stderr, "bootctl: invalid slot '%s' (expected A or B)\n", slot_arg ? slot_arg : "");
        return 2;
    }
    int other = 1 - idx;
    AvbABData d;
    if (ab_read(&d, NULL) != 0) return 1;

    d.slots[idx].priority = AVB_AB_MAX_PRIORITY;
    d.slots[idx].tries_remaining = AVB_AB_DEFAULT_TRIES;
    d.slots[idx].successful_boot = 0;
    if (slot_bootable(&d.slots[other]) && d.slots[other].priority >= AVB_AB_MAX_PRIORITY) {
        d.slots[other].priority = AVB_AB_MAX_PRIORITY - 1;
    }
    return ab_write(&d) == 0 ? 0 : 1;
}

static int cmd_get_state(const char *slot_arg) {
    int idx = parse_slot(slot_arg);
    if (idx < 0) {
        fprintf(stderr, "bootctl: invalid slot '%s'\n", slot_arg ? slot_arg : "");
        return 2;
    }
    AvbABData d;
    if (ab_read(&d, NULL) != 0) return 1;
    /* 仅 successful_boot=1 返回 good，避免试用中未确认新槽导致 nvr-edge / 平台误判 boot_confirmed=true */
    puts(slot_confirmed(&d.slots[idx]) ? "good" : "bad");
    return 0;
}

static int cmd_set_state(const char *slot_arg, const char *state_arg) {
    int idx = parse_slot(slot_arg);
    if (idx < 0 || !state_arg) {
        fprintf(stderr, "usage: bootctl set-state <A|B> <good|bad>\n");
        return 2;
    }
    AvbABData d;
    if (ab_read(&d, NULL) != 0) return 1;

    if (strcmp(state_arg, "good") == 0) {
        d.slots[idx].successful_boot = 1;
        d.slots[idx].tries_remaining = 0;
        if (d.slots[idx].priority == 0) d.slots[idx].priority = 1;
    } else if (strcmp(state_arg, "bad") == 0) {
        d.slots[idx].priority = 0;
        d.slots[idx].tries_remaining = 0;
        d.slots[idx].successful_boot = 0;
    } else {
        fprintf(stderr, "bootctl: invalid state '%s' (expected good or bad)\n", state_arg);
        return 2;
    }
    return ab_write(&d) == 0 ? 0 : 1;
}

static int cmd_get_current(void) {
    FILE *fp = fopen("/proc/cmdline", "r");
    if (!fp) return 1;
    char buf[4096];
    size_t n = fread(buf, 1, sizeof(buf) - 1, fp);
    fclose(fp);
    buf[n] = '\0';
    if (strstr(buf, "androidboot.slot_suffix=_b") || strstr(buf, "android_slotsufix=_b")) {
        puts("B");
        return 0;
    }
    if (strstr(buf, "androidboot.slot_suffix=_a") || strstr(buf, "android_slotsufix=_a")) {
        puts("A");
        return 0;
    }
    return 1;
}

static int cmd_status(void) {
    AvbABData d;
    int valid = 0;
    if (ab_read(&d, &valid) != 0) return 1;
    printf("misc=%s valid=%d version=%u.%u last_boot=%u\n",
           misc_path(), valid, d.version_major, d.version_minor, d.last_boot);
    printf("slot A: priority=%u tries=%u successful=%u bootable=%d\n",
           d.slots[0].priority, d.slots[0].tries_remaining, d.slots[0].successful_boot,
           slot_bootable(&d.slots[0]));
    printf("slot B: priority=%u tries=%u successful=%u bootable=%d\n",
           d.slots[1].priority, d.slots[1].tries_remaining, d.slots[1].successful_boot,
           slot_bootable(&d.slots[1]));
    return 0;
}

int main(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "usage: bootctl <get-primary|set-primary <A|B>|get-state <A|B>|set-state <A|B> <good|bad>|get-current|status>\n");
        return 2;
    }
    if (strcmp(argv[1], "get-primary") == 0) return cmd_get_primary();
    if (strcmp(argv[1], "set-primary") == 0 && argc == 3) return cmd_set_primary(argv[2]);
    if (strcmp(argv[1], "get-state") == 0 && argc == 3) return cmd_get_state(argv[2]);
    if (strcmp(argv[1], "set-state") == 0 && argc == 4) return cmd_set_state(argv[2], argv[3]);
    if (strcmp(argv[1], "get-current") == 0) return cmd_get_current();
    if (strcmp(argv[1], "status") == 0) return cmd_status();
    fprintf(stderr, "bootctl: unknown command or wrong args: %s\n", argv[1]);
    return 2;
}
