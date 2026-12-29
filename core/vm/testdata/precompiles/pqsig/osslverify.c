// osslverify checks pure SLH-DSA-SHA2-128s signatures (empty context) with
// OpenSSL's libcrypto (>= 3.5). It exists because the openssl command line tool
// can't read an empty message.
//
//	osslverify <base>... : for each base, verifies <base>.sig over <base>.msg
//	with <base>.pk, and checks that a copy with one flipped bit is rejected.
//
// It exits with 1 if any check fails or any file can't be read.
#include <openssl/evp.h>
#include <stdio.h>
#include <stdlib.h>

enum { PK_SIZE = 32, SIG_SIZE = 7856, MAX_FILE = 1 << 20 };

// read_file reads <base><ext> into a new buffer. It returns NULL on any error,
// including a file larger than MAX_FILE.
static unsigned char *read_file(const char *base, const char *ext, size_t *len) {
	char path[4096];
	int n = snprintf(path, sizeof(path), "%s%s", base, ext);
	if (n < 0 || (size_t)n >= sizeof(path))
		return NULL;
	FILE *f = fopen(path, "rb");
	if (f == NULL)
		return NULL;
	unsigned char *buf = malloc(MAX_FILE + 1);
	if (buf != NULL) {
		*len = fread(buf, 1, MAX_FILE + 1, f);
		if (ferror(f) || *len > MAX_FILE) {
			free(buf);
			buf = NULL;
		}
	}
	fclose(f);
	return buf;
}

// verify returns 1 for a valid signature, 0 for an invalid one and -1 if
// OpenSSL can't run the check at all.
static int verify(const unsigned char *pk, const unsigned char *sig, size_t sig_len,
                  const unsigned char *msg, size_t msg_len) {
	int ret = -1;
	EVP_PKEY *key = EVP_PKEY_new_raw_public_key_ex(NULL, "SLH-DSA-SHA2-128s", NULL, pk, PK_SIZE);
	EVP_MD_CTX *ctx = EVP_MD_CTX_new();
	if (key != NULL && ctx != NULL && EVP_DigestVerifyInit_ex(ctx, NULL, NULL, NULL, NULL, key, NULL) == 1)
		ret = EVP_DigestVerify(ctx, sig, sig_len, msg, msg_len) == 1;
	EVP_MD_CTX_free(ctx);
	EVP_PKEY_free(key);
	return ret;
}

static int check(const char *base) {
	size_t pk_len = 0, sig_len = 0, msg_len = 0;
	unsigned char *pk = read_file(base, ".pk", &pk_len);
	unsigned char *sig = read_file(base, ".sig", &sig_len);
	unsigned char *msg = read_file(base, ".msg", &msg_len);
	int ok = 0;
	if (pk == NULL || sig == NULL || msg == NULL) {
		fprintf(stderr, "FAIL %s: can't read files\n", base);
	} else if (pk_len != PK_SIZE || sig_len != SIG_SIZE) {
		fprintf(stderr, "FAIL %s: wrong key or signature size\n", base);
	} else if (verify(pk, sig, sig_len, msg, msg_len) != 1) {
		fprintf(stderr, "FAIL %s: valid signature rejected\n", base);
	} else {
		sig[SIG_SIZE / 2] ^= 1;
		ok = verify(pk, sig, sig_len, msg, msg_len) == 0;
		if (!ok)
			fprintf(stderr, "FAIL %s: changed signature not rejected\n", base);
	}
	free(pk);
	free(sig);
	free(msg);
	return ok;
}

int main(int argc, char **argv) {
	int ok = 0;
	for (int i = 1; i < argc; i++)
		ok += check(argv[i]);
	printf("openssl verified %d/%d\n", ok, argc - 1);
	return argc > 1 && ok == argc - 1 ? 0 : 1;
}
