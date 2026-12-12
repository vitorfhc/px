package main

import (
	"math/rand/v2"
	"strings"
)

// randomLabel is the label px env picks when none is given: a random
// adjective_noun, like Docker's container names. extension/names.js gives
// each Chrome profile its first label from the same words.
func randomLabel() string {
	return adjectives[rand.IntN(len(adjectives))] + "_" + nouns[rand.IntN(len(nouns))]
}

var adjectives = strings.Fields(`agile amber bold brave brisk calm candid clever cosmic crisp curious daring dapper eager
fancy fierce gentle giddy glad golden happy hardy honest humble jolly keen kind lively loyal lucky mellow merry mighty
misty modest nimble noble plucky proud quick quiet rapid ready rosy rustic sharp shiny silent sleepy snappy solid spry
steady stoic sunny swift tidy vivid witty zesty`)

var nouns = strings.Fields(`badger beacon bison canyon cedar comet coral crane ember falcon fern finch fox gecko glacier
harbor hawk heron ibis iris jaguar kestrel koala lark lemur lynx maple marten meadow mesa moose newt oak orca osprey otter
owl panda pebble pine plover puffin quail raven reef river robin sparrow spruce stork summit swan tapir thistle tiger
toucan trout tulip walrus willow wolf wren yak zebra`)
