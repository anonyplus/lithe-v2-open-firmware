"""Independent JSON Schema contracts for the controls accepted by the API."""
import json
from pathlib import Path
import unittest
from jsonschema import Draft202012Validator

ROOT = Path(__file__).resolve().parents[2]


class ApiSchemaTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.schema = json.loads((ROOT / 'internal/httpapi/schema.json').read_text())
        Draft202012Validator.check_schema(cls.schema)
        cls.submit = Draft202012Validator(cls.schema | {"$ref": "#/$defs/submit"})

    def test_every_writable_field_has_appropriate_value_contract(self):
        numbers = {"treble": [-6, 0, 6], "mid": [-6, 0, 6], "bass": [-6, 0, 6], "balance": [-6, 0, 6],
                   "preset_index": [0, 4], "output": [0, 3], "volume_automation": [0, 37, 100],
                   "volume_aes67_mic": [0, 37, 100], "volume_phone_ptt": [0, 37, 100]}
        booleans = ["loudness", "night_mode", "bluetooth_available", "aux_available",
                    "airplay_available", "airplay_auth_enabled", "bluetooth_pairable", "cast_available", "spotify_available", "aux_exclusive"]
        for field, values in numbers.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    self.submit.validate({"id": "bench", "field": field, "value": value})
        for field in booleans:
            for value in (False, True):
                self.submit.validate({"id": "bench", "field": field, "value": value})
        self.assertEqual(len(numbers) + len(booleans), 19)

    def test_invalid_readonly_unknown_and_out_of_range_commands_are_rejected(self):
        for field, value in [("treble", 7), ("preset_index", 5), ("output", 4), ("loudness", 1),
                             ("bluetooth_pairable", 2), ("volume_automation", -1), ("volume_phone_ptt", 101),
                             ("airplay_password_set", True), ("factory_reset", True), ("bass", None)]:
            with self.subTest(field=field, value=value):
                self.assertFalse(self.submit.is_valid({"id": "bench", "field": field, "value": value}))


if __name__ == '__main__': unittest.main()
