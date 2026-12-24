- Choose how many checks and closes run at once, from 1 to 6, in Dev flow's
  settings (**Checks and closes at once**). It stays 2 until you change it.
  Choose more only if your projects line up their own heavy work.
- A check or a close that only waits in the project's own line lets the next
  one run meanwhile. Say in the contract which words your commands print while
  they wait: `"waitLine": ": waiting"`. Update Dev flow before you add the
  field, because earlier versions refuse it.
