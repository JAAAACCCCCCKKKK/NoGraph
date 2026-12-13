"""nograph: the default command-line client for NoGraph."""

from importlib.metadata import PackageNotFoundError, version

# The version is set once, in pyproject.toml, and read back from the installed
# package's metadata.
try:
    __version__ = version("nograph-cli")
except PackageNotFoundError:  # imported from a source tree that was never installed
    __version__ = "0+unknown"
