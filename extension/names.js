// Each profile's first label is a random adjective_noun, like Docker's
// container names, picked once and kept in storage.
const adjectives = ("agile amber bold brave brisk calm candid clever cosmic crisp curious daring dapper eager fancy " +
  "fierce gentle giddy glad golden happy hardy honest humble jolly keen kind lively loyal lucky mellow merry mighty " +
  "misty modest nimble noble plucky proud quick quiet rapid ready rosy rustic sharp shiny silent sleepy snappy solid " +
  "spry steady stoic sunny swift tidy vivid witty zesty").split(" ");
const nouns = ("badger beacon bison canyon cedar comet coral crane ember falcon fern finch fox gecko glacier harbor " +
  "hawk heron ibis iris jaguar kestrel koala lark lemur lynx maple marten meadow mesa moose newt oak orca osprey otter " +
  "owl panda pebble pine plover puffin quail raven reef river robin sparrow spruce stork summit swan tapir thistle " +
  "tiger toucan trout tulip walrus willow wolf wren yak zebra").split(" ");
const pick = (a) => a[Math.floor(Math.random() * a.length)];

async function savedLabel() {
  const { label } = await chrome.storage.local.get("label");
  if (label) return label;
  const fresh = `${pick(adjectives)}_${pick(nouns)}`;
  await chrome.storage.local.set({ label: fresh });
  return fresh;
}
