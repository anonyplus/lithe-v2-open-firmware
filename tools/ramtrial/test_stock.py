from copy import deepcopy
import unittest
from stock_probe import validate_origin, PATHS
from compare_stock import compare


def fixture():
    return [{"schema_version": 1, "utc": f"2026-11-17T18:00:0{i}+00:00", "target_fingerprint": "a" * 64,
             "descriptors": {p: {"status": "observed", "bytes": 100, "sha256": "a" * 64} for p in PATHS},
             "listeners": {"airplay_listener": "reachable", "cast_listener": "reachable"}} for i in range(3)]


class StockObservationTests(unittest.TestCase):
    def test_missing_changed_and_unreachable_are_not_passes(self):
        samples = fixture()
        self.assertTrue(compare(samples)["observed_checks_passed"])
        self.assertFalse(compare(samples)["full_functional_coexistence_proven"])
        for mutation in ("changed", "missing", "unreachable"):
            v = deepcopy(samples)
            if mutation == "changed": v[1]["descriptors"][PATHS[0]]["sha256"] = "b" * 64
            if mutation == "missing": del v[2]["descriptors"][PATHS[1]]
            if mutation == "unreachable":
                for s in v: s["listeners"]["cast_listener"] = "unreachable"
            self.assertFalse(compare(v)["observed_checks_passed"])

    def test_wrong_unit_and_reordered_samples_are_rejected(self):
        v = fixture();v[1]["target_fingerprint"] = "other"
        with self.assertRaises(ValueError): compare(v)
        with self.assertRaises(ValueError): compare(fixture()[::-1])

    def test_only_expected_local_stock_origin_is_accepted(self):
        self.assertEqual(validate_origin("http://192.0.2.55:38400"), "192.0.2.55")
        for origin in ["http://example.com:38400", "http://169.254.169.254:38400", "http://8.8.8.8:38400",
                       "http://user:pass@192.0.2.55:38400", "http://192.0.2.55:7000", "http://192.0.2.55:38400/reset"]:
            with self.assertRaises(ValueError): validate_origin(origin)


if __name__ == "__main__": unittest.main()
