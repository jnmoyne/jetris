"""NATS CLI contexts, resolved as the `nats` CLI does.

A context is $XDG_CONFIG_HOME/nats/context/<name>.json (~/.config by default);
nats/context.txt names the selected one.
"""

import json
import os
import ssl
from dataclasses import dataclass, field
from importlib.util import find_spec

DEFAULT_URL = "nats://127.0.0.1:4222"


class ContextError(Exception):
    """A context that cannot be found, read, or connected with."""


@dataclass
class Settings:
    name: str = ""
    js_domain: str = ""
    connect_kwargs: dict = field(default_factory=dict)  # for nats.connect


def parent_dir():
    parent = os.environ.get("XDG_CONFIG_HOME", "")
    if parent:
        return parent
    home = os.path.expanduser("~")
    if not home or home == "~":
        raise ContextError("cannot determine home directory")
    return os.path.join(home, ".config")


def selected_context():
    try:
        with open(os.path.join(parent_dir(), "nats", "context.txt"), encoding="utf-8") as f:
            return f.read().strip()
    except OSError:
        return ""


def _str(cfg, key):
    v = cfg.get(key)
    return v if isinstance(v, str) else ""


def load(name=""):
    """Read a context as (name, JSON object): the named one, the file itself for an
    absolute path, the selected one for an empty name ({} when there is none)."""
    if os.path.isabs(name):
        path = name
        name = os.path.splitext(os.path.basename(name))[0]
    else:
        name = name or selected_context()
        if not name:
            return "", {}
        if ".." in name or os.sep in name:
            raise ContextError(f"invalid context name {name}")
        path = os.path.join(parent_dir(), "nats", "context", name + ".json")
        if not os.path.exists(path):
            raise ContextError(f'unknown context "{name}"')
    try:
        with open(path, encoding="utf-8") as f:
            cfg = json.load(f)
    except (OSError, ValueError) as e:
        raise ContextError(f"context {name}: {e}") from e
    if not isinstance(cfg, dict):
        raise ContextError(f"context {name}: not a JSON object")
    return name, cfg


def resolve(name=""):
    """A context as connection options. Settings this agent cannot honour are
    refused by name."""
    name, cfg = load(name)
    kwargs = {"servers": [u.strip() for u in _str(cfg, "url").split(",") if u.strip()] or [DEFAULT_URL]}

    for key, what in (("socks_proxy", "a SOCKS proxy"), ("nsc", "an nsc lookup"),
                      ("windows_cert_store", "a Windows certificate store")):
        if cfg.get(key):
            raise ContextError(f"context {name} asks for {what} ({key}), which this agent cannot do: "
                               "pass --server, or use a context without it")

    # In the CLI's order of precedence: user/password, a creds file (the only
    # path it expands environment variables in), an nkey seed file.
    user, creds, nkey = _str(cfg, "user"), os.path.expandvars(_str(cfg, "creds")), _str(cfg, "nkey")
    if user:
        kwargs["user"] = user
        kwargs["password"] = _str(cfg, "password")
    elif creds:
        _need_nkeys(name, "creds")
        kwargs["user_credentials"] = os.path.expanduser(creds)
    elif nkey:
        _need_nkeys(name, "nkey")
        kwargs["nkeys_seed"] = os.path.expanduser(nkey)
    if _str(cfg, "token"):
        kwargs["token"] = _str(cfg, "token")

    cert, key, ca = _str(cfg, "cert"), _str(cfg, "key"), _str(cfg, "ca")
    tls_first = cfg.get("tls_first") is True
    if (cert and key) or ca or tls_first:
        try:
            ctx = ssl.create_default_context(purpose=ssl.Purpose.SERVER_AUTH)
            if ca:
                ctx.load_verify_locations(cafile=os.path.expanduser(ca))
            if cert and key:
                ctx.load_cert_chain(certfile=os.path.expanduser(cert), keyfile=os.path.expanduser(key))
        except (OSError, ssl.SSLError) as e:
            raise ContextError(f"context {name}: TLS files: {e}") from e
        kwargs["tls"] = ctx
        if tls_first:
            kwargs["tls_handshake_first"] = True

    if _str(cfg, "inbox_prefix"):
        kwargs["inbox_prefix"] = _str(cfg, "inbox_prefix")

    return Settings(name=name, js_domain=_str(cfg, "jetstream_domain"), connect_kwargs=kwargs)


def _need_nkeys(name, what):
    if find_spec("nkeys") is None:
        raise ContextError(f"context {name} authenticates with {what}, which needs the nkeys package: "
                           "install it (pip install nkeys, or the python-mk2[nkeys] extra)")
