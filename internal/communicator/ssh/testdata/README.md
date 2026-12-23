# Test data

This directory contains **test data** to enable testing of the SSH communicator used in the remote provisioner.

## Whoa, what's that private key doing here?

For the sake of all the humans, bots and scanners: **DO NOT PANIC**

The attached private key is **not** used anywhere except in tests
and is provided merely for convenience, speed and stability of tests,
i.e. it is preferred over generating the keypair during testing.

## How to generate keys?

### SSH Certificates (Legacy PEM format)

```sh
# (Host) CA key pair
ssh-keygen -t rsa -b 2048 -N "" -C "" -m PEM -f host_ca_rsa-2k

# Host key pair
ssh-keygen -t rsa -b 2048 -N "" -C "" -m PEM -f server_host_rsa-2k

# Host certificate (of pubkey)
ssh-keygen -t ssh-rsa -C "" -s host_ca_rsa-2k -I "ca-test" -n "127.0.0.1" server_host_rsa-2k.pub
```

```sh
# (User) CA key pair
ssh-keygen -t rsa -b 2048 -N "" -C "" -m PEM -f client_ca_and_host_rsa-2k

# User key pair
ssh-keygen -t rsa -b 2048 -N "" -C "" -m PEM -f client_rsa-2k

# User certificate (of pubkey)
ssh-keygen -t ssh-rsa -C "" -s client_ca_and_host_rsa-2k -I "user" -n "user" client_rsa-2k.pub
```

### Simple key pair (OpenSSH format)

```
ssh-keygen -t rsa -b 2048 -N "" -C "" -f unmatched_rsa-2k
```
