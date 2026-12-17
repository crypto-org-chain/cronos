import io

from .utils import Tee, merge_genesis


def test_tee_flush():
    class Stream(io.StringIO):
        flushes = 0

        def flush(self):
            self.flushes += 1
            super().flush()

    first, second = Stream(), Stream()
    print("progress", file=Tee(first, second), flush=True)
    assert first.getvalue() == second.getvalue() == "progress\n"
    assert first.flushes == second.flushes == 1


def test_merge_genesis():
    g = merge_genesis(
        {"app_state": {"auth": {"accounts": [1]}}},
        {"app_state": {"auth": {"accounts": [2]}}},
    )
    assert g["app_state"]["auth"]["accounts"] == [1, 2]
