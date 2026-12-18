"""Type a line, Tab, and Enter into an interactive bash on a pty, and print
the arguments the completed line ran `corex` with: what readline really
inserted. Usage: complete_pty.py BASH SCRIPT LINE (cwd: where files are)."""
import os
import pty
import select
import sys
import time

bash, script, line = sys.argv[1], sys.argv[2], sys.argv[3]
pid, fd = pty.fork()
if pid == 0:
    os.execv(bash, [bash, "--norc", "--noprofile", "-i"])


def read_until(marker, timeout=20.0):
    out, end = b"", time.time() + timeout
    while time.time() < end and marker not in out:
        r, _, _ = select.select([fd], [], [], 0.05)
        if r:
            try:
                out += os.read(fd, 4096)
            except OSError:
                break
    return out.decode(errors="replace")


setup = "PS1='$ '; source '%s'; corex() { printf 'ARGS'; printf '<%%s>' \"$@\"; printf '\\n'; }; echo RE''ADY\n" % script
os.write(fd, setup.encode())
read_until(b"READY\r\n")
os.write(fd, (line + "\t\n").encode())
out = read_until(b">\r\n")
os.write(fd, b"exit\n")
for l in out.splitlines():
    if l.startswith("ARGS"):
        print(l[len("ARGS"):].strip())
        break
