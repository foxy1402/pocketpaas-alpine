# Low-Memory Optimization Guide for Alpine Linux (128MB RAM VPS)

Set up a temporary physical swap file on NVMe storage to prevent OOM crashes during package updates, then configure a high-priority **zRAM** (compressed RAM) layer for ongoing performance.

> **Tip for `vi` users:** press `i` to enter edit mode, `Esc` to return to command mode, then type `:wq` and press Enter to save and quit.

---

## Step 1: Create a Physical Swap File (Safety Net)

Create a 256MB disk-based swap file so Alpine doesn't run out of memory during `apk update` or package installs.

```bash
dd if=/dev/zero of=/swapfile bs=1M count=256
chmod 600 /swapfile
mkswap /swapfile
swapon /swapfile
```

---

## Step 2: Install and Configure zRAM

Install the zRAM utilities and configure compressed RAM swap using the `zstd` algorithm.

```bash
apk update
apk add zram-init
```

Open the config file in vi:

```bash
vi /etc/conf.d/zram-init
```

Set the following values:

```text
num_devices=1
type0=swap
flag0=
size0=256
algo0=zstd
```

---

## Step 3: Optimize Kernel Memory Parameters

Tune the kernel to aggressively use zRAM and protect the filesystem cache.

```bash
echo "vm.swappiness = 100" >> /etc/sysctl.conf
echo "vm.vfs_cache_pressure = 50" >> /etc/sysctl.conf
sysctl -p
```

---

## Step 4: Enable Persistence and Start Services

Make zRAM and the swap file survive reboots.

```bash
rc-update add zram-init default
rc-service zram-init restart
echo "/swapfile none swap sw,priority=1 0 0" >> /etc/fstab
swapon /swapfile 2>/dev/null || true
```

---

## Step 5: Verify the Deployment

Confirm both zRAM and the physical swap file are active.

```bash
free -h
cat /proc/swaps
```

`zram0` should show a higher priority than `/swapfile`.
