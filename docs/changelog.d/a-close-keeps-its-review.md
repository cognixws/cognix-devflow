- A close that a restart cut, and that ended before it could read its review
  again, keeps that review: the next close of the same commit reads it. Before,
  it asked for a second one, also when the first had passed.
- While COGNIX[WS] does not answer, a check or a close waits up to 20 minutes
  instead of 2, and goes on when it answers. That time no longer counts for the
  21 minutes a review has.
