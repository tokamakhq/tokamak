import unittest
from unittest.mock import patch
import pilot
class PilotTests(unittest.TestCase):
 def test_development_and_holdout_are_distinct(self):
  rows=pilot.cases();self.assertEqual(len(rows),50);self.assertEqual(len({r["id"] for r in rows}),50);self.assertEqual(sum(r["split"]=="dev" for r in rows),40)
 def test_rubric_requires_exact_grounded_result(self):
  expected=pilot.cases()[0]["expected"]
  self.assertTrue(pilot.accepted('{"crates":3,"day":1,"color":"blue"}',expected));self.assertFalse(pilot.accepted('{"crates":4,"day":1,"color":"blue"}',expected));self.assertFalse(pilot.accepted('HTTP 200',expected))
 def test_failed_attempt_is_closed_and_reported(self):
  calls=[]
  def post(origin,token,path,body,run_id=None):
   calls.append((path,body,run_id))
   if path=="/v1/workload-runs":return {"id":"test-run"}
   if path=="/v1/chat/completions":raise TimeoutError()
   if path=="/v1/outcomes":return {"data":{"id":1}}
   return {}
  with patch.object(pilot,"post",post):result=pilot.run_case("https://example.test","secret","m","summary-v1",pilot.cases()[0],"candidate")
  self.assertFalse(result["rubric_pass"]);self.assertEqual(calls[2][1]["state"],"failed");self.assertEqual(calls[3][1]["run_ids"],["test-run"]);self.assertNotIn("secret",str(result))
if __name__=="__main__":unittest.main()
