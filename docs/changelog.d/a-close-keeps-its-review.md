- A close that ended before it could read what its review said keeps that review:
  the next close of the same commit reads it, PASS or FIX. Before, it asked for a
  second one, which could pass and hide a FIX that nobody had seen. It happened
  after a restart, when COGNIX[WS] stopped answering, and when the time was over.
- While COGNIX[WS] does not answer, a check, a close or a land that is about to
  start waits up to 20 minutes instead of 2, and goes on when it answers. That
  time is added to the 21 minutes a review has.
- Cancel ends a check or a close that waits for COGNIX[WS] at once. Before, it kept
  its place until the wait was over.
