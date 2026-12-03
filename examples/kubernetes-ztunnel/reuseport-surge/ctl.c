#include <arpa/inet.h>
#include <dirent.h>
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <unistd.h>

#define LINK "/handoff/enroll.sock"
#define ZDS  "/var/run/cilium/ztunnel.sock"

static void check(int ok, const char *label)
{
	if (!ok) {
		perror(label);
		exit(1);
	}
}
static void activate(void)
{
	if (symlink(ZDS, LINK) && errno != EEXIST) {
		perror("enrollment link");
		exit(1);
	}
}
static int owned(unsigned long inode)
{
	char file[128], ref[128], expected[64];
	snprintf(expected, sizeof expected, "socket:[%lu]", inode);
	DIR *d = opendir("/proc/1/fd");
	if (!d)
		return 0;
	struct dirent *e;
	int found = 0;
	while ((e = readdir(d))) {
		if (e->d_name[0] == '.' || strlen(e->d_name) > 16)
			continue;
		snprintf(file, sizeof file, "/proc/1/fd/%.16s", e->d_name);
		ssize_t n = readlink(file, ref, sizeof(ref) - 1);
		if (n < 0)
			continue;
		ref[n] = 0;
		if (!strcmp(ref, expected)) {
			found = 1;
			break;
		}
	}
	closedir(d);
	return found;
}
static int own_listener(const char *ip, int port)
{
	FILE *f = fopen("/proc/net/tcp", "r");
	if (!f)
		return 0;
	char buf[600];
	unsigned a, p, st;
	unsigned long ino;
	int ok = 0;
	while (fgets(buf, sizeof buf, f)) {
		if (sscanf(buf, "%*s %x:%x %*s %x %*s %*s %*s %*s %*s %lu", &a,
			   &p, &st, &ino) == 4 &&
		    st == 10 && a == inet_addr(ip) && p == (unsigned)port &&
		    owned(ino)) {
			ok = 1;
			break;
		}
	}
	fclose(f);
	return ok;
}
static int get_http(const char *ip, int port, const char *path)
{
	if (!own_listener(ip, port)) {
		fprintf(stderr, "PID 1 does not own %s:%d\n", ip, port);
		return 1;
	}
	int s = socket(AF_INET, SOCK_STREAM, 0);
	check(s >= 0, "socket");
	struct sockaddr_in addr = {
		.sin_family = AF_INET,
		.sin_port = htons(port),
		.sin_addr.s_addr = inet_addr(ip)
	};
	struct timeval t = { .tv_sec = 2 };
	setsockopt(s, SOL_SOCKET, SO_RCVTIMEO, &t, sizeof t);
	check(connect(s, (struct sockaddr *)&addr, sizeof addr) == 0, "connect");
	dprintf(s, "GET %s HTTP/1.0\r\nHost: localhost\r\nConnection: close\r\n\r\n",
		path);
	FILE *f = fdopen(s, "r");
	check(f != NULL, "fdopen");
	char line[1024];
	int status = 0;
	check(fgets(line, sizeof line, f) != NULL, "http status");
	sscanf(line, "HTTP/%*s %d", &status);
	while (fgets(line, sizeof line, f) && strcmp(line, "\r\n") &&
	       strcmp(line, "\n")) {
	}
	char buf[8192];
	size_t n;
	while ((n = fread(buf, 1, sizeof buf, f)))
		fwrite(buf, 1, n, stdout);
	int err = ferror(f);
	fclose(f);
	return err || status != 200 ? 1 : 0;
}
int main(int argc, char **argv)
{
	if (argc != 2)
		return 2;
	const char *uid = getenv("POD_UID"), *slot = getenv("DEMO_SLOT");
	if (!uid || !slot || (strcmp(slot, "0") && strcmp(slot, "1")))
		return 2;
	uint32_t hash = 2166136261u;
	for (const char *p = uid; *p; p++)
		hash = (hash ^ (unsigned char)*p) * 16777619u;
	char ip[24], config[128];
	snprintf(ip, sizeof ip, "127.%d.%d.%d", 1 + (int)((hash >> 16) % 253),
		 1 + (int)((hash >> 8) & 253), 1 + (int)(hash & 253));
	int admin = 16100 + atoi(slot);
	if (!strcmp(argv[1], "start")) {
		check(setenv("READINESS_BIND_ADDRESS", ip, 1) == 0,
		      "readiness env");
		snprintf(config, sizeof config,
			 "{\"proxyAdminPort\":%d,\"statsPort\":0,\"proxyMetadata\":{}}",
			 admin);
		check(setenv("PROXY_CONFIG", config, 1) == 0, "admin env");
		if (!strcmp(getenv("DEMO_BOOTSTRAP") ?: "", "true"))
			activate();
		fprintf(stderr,
			"instance=%s readiness=%s:15021 admin=127.0.0.1:%d stats=ephemeral\n",
			uid, ip, admin);
		execl("/usr/local/bin/ztunnel", "ztunnel", "proxy", "ztunnel",
		      (char *)NULL);
		perror("exec ztunnel");
		return 1;
	}
	if (!strcmp(argv[1], "ready"))
		return get_http(ip, 15021, "/healthz/ready");
	if (!strcmp(argv[1], "state"))
		return get_http("127.0.0.1", admin, "/config_dump");
	if (!strcmp(argv[1], "activate")) {
		activate();
		return 0;
	}
	if (!strcmp(argv[1], "retire")) {
		if (unlink(LINK) && errno != ENOENT) {
			perror("unlink");
			return 1;
		}
		return 0;
	}
	if (!strcmp(argv[1], "arm") || !strcmp(argv[1], "drain-ok")) {
		const char *path =
			!strcmp(argv[1], "arm") ? "/handoff/armed" : "/handoff/drain-ok";
		FILE *f = fopen(path, "w");
		check(f != NULL, "write handoff marker");
		return fclose(f) != 0;
	}
	if (!strcmp(argv[1], "prestop")) {
		if (access("/handoff/armed", F_OK))
			return 0;
		for (int i = 0; i < 100; i++) {
			if (!access("/handoff/drain-ok", F_OK))
				return 0;
			sleep(1);
		}
		return 0;
	}
	if (!strcmp(argv[1], "listeners")) {
		DIR *d = opendir("/proc/1/fd");
		check(d != NULL, "proc fds");
		struct dirent *e;
		while ((e = readdir(d))) {
			char f[96], v[128];
			snprintf(f, sizeof f, "/proc/1/fd/%.16s", e->d_name);
			ssize_t n = readlink(f, v, sizeof(v) - 1);
			if (n > 0) {
				v[n] = 0;
				unsigned long ino;
				if (sscanf(v, "socket:[%lu]", &ino) == 1)
					printf("%lu\n", ino);
			}
		}
		closedir(d);
		return 0;
	}
	return 2;
}
