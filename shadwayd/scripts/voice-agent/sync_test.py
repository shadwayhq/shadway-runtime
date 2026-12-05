"""Checks the tool set sync.py publishes, without calling Retell.

Run from the repo root: python3 -m unittest discover -s shadwayd/scripts/voice-agent -p '*_test.py'
"""

import pathlib
import unittest

import sync

PROMPT = (pathlib.Path(__file__).parent / "prompt.md").read_text()


class ToolsTest(unittest.TestCase):
    def setUp(self):
        self.tools = {t["name"]: t for t in sync.tools("https://api.example.com")}

    def test_names_are_unique(self):
        self.assertEqual(len(self.tools), len(sync.tools("https://api.example.com")))

    # Publishing replaces every general tool, so the keypad tool must be in the
    # list or the agent can't get past a phone menu.
    def test_publishes_the_keypad_tool(self):
        press = self.tools.get("press_digit")
        self.assertIsNotNone(press, "press_digit tool missing")
        self.assertEqual(press["type"], "press_digit")
        self.assertTrue(press["description"])
        self.assertLessEqual(press.get("delay_ms", 1000), 5000)

    def test_prompt_limits_what_the_keypad_enters(self):
        self.assertIn("press_digit", PROMPT)
        self.assertIn("never enter", PROMPT.lower())


class HoldTest(unittest.TestCase):
    # A quiet hold queue must outlast Retell's 10-minute default silence timeout.
    def test_silence_timeout_outlasts_a_hold(self):
        settings = sync.agent_settings("https://api.example.com")
        self.assertGreaterEqual(settings["end_call_after_silence_ms"], 20 * 60 * 1000)
        self.assertEqual(settings["webhook_url"], "https://api.example.com/ingress/phone")

    # Retell treats this exact reply as silence; a hold without it would have the
    # agent talking over hold music and recordings.
    def test_prompt_stays_silent_on_hold(self):
        self.assertIn("## Hold", PROMPT)
        self.assertIn("reply exactly: NO_RESPONSE_NEEDED", PROMPT)
        self.assertIn("Never hang up because a hold is long", PROMPT)


class ModelTest(unittest.TestCase):
    # The model is pinned in the repo; left unset, Retell keeps whatever the agent
    # was created with, which is how agents stayed on an old model.
    def test_model_is_pinned(self):
        self.assertEqual(sync.MODEL, "claude-5.5-sonnet")


if __name__ == "__main__":
    unittest.main()
