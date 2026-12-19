"""Verify detached signatures using OpenSSH's allowed_signers format."""

import subprocess
from pathlib import Path
from tempfile import TemporaryDirectory


def verify(data, signature, signers, identity, namespace):
    if not signers.strip():
        raise ValueError(f"No trusted signer configured for {namespace}")
    with TemporaryDirectory() as tmp:
        allowed, sig = Path(tmp) / "allowed_signers", Path(tmp) / "signature"
        allowed.write_text(signers + "\n")
        sig.write_text(signature)
        subprocess.run(["ssh-keygen", "-q", "-Y", "verify", "-f", allowed, "-I", identity,
                        "-n", namespace, "-s", sig], input=data,
                       capture_output=True, check=True)
