import unittest
from compare_processes import compare

SHA = "a" * 64


def fixture():
    common = "schema\t1\nboot\tboot\nfw_type\ttmpfs\nvisibility\tcomplete\nstock\tluci\t10\t100\nowner\tluci\t10\t/dev/ttyS0\n"
    return [common + "uptime\t1\ntrial_requested\t\ntrial_state\tnot_requested\n",
            common + f"uptime\t2\ntrial_requested\t20\ntrial_state\tpresent\ntrial\t20\t/fw/stage1_test/speakerd\t{SHA}\ntrial_socket\ttcp\t0100007F:A001\t0A\n",
            common + "uptime\t3\ntrial_requested\t20\ntrial_state\tabsent\n"]


class ProcessSnapshotTests(unittest.TestCase):
    def test_same_unit_sampled_trial_passes_with_limits(self):
        result = compare(fixture(), SHA)
        self.assertTrue(result["observed_checks_passed"])
        self.assertFalse(result["full_functional_coexistence_proven"])

    def test_restart_device_open_wrong_digest_visibility_and_lan_bind_fail(self):
        for before, after in [("luci\t10\t100", "luci\t11\t101"), (SHA, "b" * 64),
                              ("visibility\tcomplete", "visibility\tincomplete"),
                              ("0100007F:A001", "00000000:A001"), ("tmpfs", "jffs2")]:
            samples = fixture();samples[1] = samples[1].replace(before, after)
            self.assertFalse(compare(samples, SHA)["observed_checks_passed"])
        samples = fixture();samples[1] += "trial_error\thardware_device_open\n"
        self.assertFalse(compare(samples, SHA)["observed_checks_passed"])
        samples = fixture();samples[2] = samples[2].replace("trial_state\tabsent", "trial_state\tpresent")
        self.assertFalse(compare(samples, SHA)["observed_checks_passed"])


if __name__ == "__main__": unittest.main()
