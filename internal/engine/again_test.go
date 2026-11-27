package engine_test

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/forkcloser/go-mdns/internal/engine"
	"github.com/forkcloser/go-mdns/internal/wire"
	"github.com/forkcloser/go-mdns/mdnstest"
)

// all is what a neighbour has heard said to all, that has not been
// taken yet.
func (n *neighbour) all() []heard {
	var said []heard

	for len(n.heard) > 0 {
		if got := <-n.heard; got.group && got.Header.Response {
			said = append(said, got)
		}
	}

	return said
}

// twice is the records that were answers said to all twice within a
// second on one link, which RFC 6762 section 6 forbids.
func twice(said []heard) []string {
	var (
		found []string
		last  = map[string]time.Time{}
	)

	for _, message := range said {
		for _, record := range message.Answers {
			if record.TTL == 0 {
				continue
			}

			key := fmt.Sprintf("on %s: %v, type %d, %+v", message.on, record.Name, record.Type(), record.Data)

			if before, heard := last[key]; heard && message.at.Sub(before) < time.Second {
				found = append(found, fmt.Sprintf("%s, %s apart", key, message.at.Sub(before)))
			}

			last[key] = message.at
		}
	}

	return found
}

// A set that changes half a second after it was said: what changed is
// said at once (RFC 6762 section 8.4), and what did not was said half a
// second ago, and is not said again before a second has passed (6).
func TestASetChangedJustAfterItWasSaid(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var network mdnstest.Network

		other := join(t, &network, port("en0", lan, 2))
		host := open(t, engine.Config{Network: network.Host(port("en0", lan, 1))})

		done := <-publish(t, host, engine.Set{Records: service()})
		if done.err != nil {
			t.Fatal(done.err)
		}

		time.Sleep(500 * time.Millisecond)

		changed := service()
		changed[2].Data = wire.Text{Strings: []string{"path=/new"}}

		if err := done.Update(changed); err != nil {
			t.Fatal(err)
		}

		// What did not change was not said when the set was said again,
		// and is not taken for said then: asked for, it is answered a
		// second after it was said, not a second after the set was.
		time.Sleep(100 * time.Millisecond)
		other.ask(t, query(instanceName(), wire.TypeSRV))

		time.Sleep(10 * time.Second)
		synctest.Wait()

		said := other.all()

		if found := twice(said); len(found) > 0 {
			t.Errorf("said to all twice within a second: %v", found)
		}

		// When each record was said, from when the set was published.
		var text, service []time.Duration

		for _, message := range said {
			for _, record := range message.Answers {
				switch {
				case reflect.DeepEqual(record, changed[2]):
					text = append(text, message.at.Sub(done.at))
				case reflect.DeepEqual(record, changed[1]):
					service = append(service, message.at.Sub(done.at))
				}
			}
		}

		const half = 500 * time.Millisecond

		if want := []time.Duration{half, half + time.Second, half + 3*time.Second}; !reflect.DeepEqual(text, want) {
			t.Errorf("what changed was said %v after the set was published, want %v", text, want)
		}

		if want := []time.Duration{0, time.Second, half + 3*time.Second}; !reflect.DeepEqual(service, want) {
			t.Errorf("what did not change was said %v after the set was published, want %v", service, want)
		}
	})
}

// A host that gains a second address half a second after it said the
// first: the two are one set, this host's alone, and the first said a
// moment ago is said again with the second. Left out, its hearers
// would forget it a second after they heard the second (RFC 6762
// section 10.2).
func TestASecondAddressJustAfterTheFirstWasSaid(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var network mdnstest.Network

		other := join(t, &network, port("en0", lan, 2))
		machine := network.Host(port("en0", lan, 1))
		host := open(t, engine.Config{Network: machine})

		if done := <-publish(t, host, engine.Set{Host: hostName()}); done.err != nil {
			t.Fatal(done.err)
		}

		time.Sleep(500 * time.Millisecond)
		other.drain()

		changed := time.Now()

		machine.Plug(mdnstest.Port{Interface: "en0", Wire: lan, Addrs: []netip.Prefix{
			netip.MustParsePrefix("192.0.2.1/24"),
			netip.MustParsePrefix("192.0.2.5/24"),
		}})

		time.Sleep(10 * time.Second)
		synctest.Wait()

		var said []time.Duration

		for _, message := range other.all() {
			var addresses []string

			for _, record := range message.Answers {
				if data, ok := record.Data.(wire.Address); ok {
					addresses = append(addresses, data.Addr.String())
				}
			}

			if len(addresses) == 0 {
				continue
			}

			slices.Sort(addresses)

			if want := []string{"192.0.2.1", "192.0.2.5"}; !reflect.DeepEqual(addresses, want) {
				t.Errorf("%s after the second address came, said %v, want %v", message.at.Sub(changed), addresses, want)
			}

			said = append(said, message.at.Sub(changed))
		}

		if want := []time.Duration{0, time.Second, 3 * time.Second}; !reflect.DeepEqual(said, want) {
			t.Errorf("the addresses were said %v after the second came, want %v", said, want)
		}
	})
}

// A record that is to be answered while its name is asked for again is
// not answered then, and is not taken for said: when the name is kept,
// the set is said without it only if it was said within the second.
func TestToBeAnsweredWhileItsNameIsAskedForAgain(t *testing.T) {
	t.Parallel()

	theirs := service()[2]
	theirs.Data = wire.Text{Strings: []string{"path=/theirs"}}

	// How long the name is asked for again, after another said something
	// else of it, is drawn: the answer falls due before the name is kept
	// in some rounds and after in others.
	for range 40 {
		synctest.Test(t, func(t *testing.T) {
			var network mdnstest.Network

			other := join(t, &network, port("en0", lan, 2))
			host := open(t, engine.Config{Network: network.Host(port("en0", lan, 1))})

			done := <-publish(t, host, engine.Set{Records: service()[1:]})
			if done.err != nil {
				t.Fatal(done.err)
			}

			time.Sleep(3100 * time.Millisecond)
			other.ask(t, query(instanceName(), wire.TypeTXT))
			time.Sleep(100 * time.Millisecond)
			other.answer(t, "en0", theirs)

			time.Sleep(10 * time.Second)
			synctest.Wait()

			var text time.Time

			for _, message := range other.all() {
				kinds := map[uint16]bool{}
				for _, record := range message.Answers {
					kinds[record.Type()] = true
				}

				if kinds[wire.TypeTXT] {
					text = message.at
				}

				if kinds[wire.TypeSRV] && !kinds[wire.TypeTXT] && message.at.Sub(text) >= time.Second {
					t.Errorf(
						"the set was said %s after it was published without the record asked for, said %s before",
						message.at.Sub(done.at), message.at.Sub(text),
					)
				}
			}
		})
	}
}

// A record that is asked for and answered to all between the second
// time it is said and the third is not said the third time, when that
// is less than a second after the answer: the answer was the third. And
// asked for again before then, it is answered a second after it was.
func TestAnsweredJustBeforeItIsSaidAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var network mdnstest.Network

		other := join(t, &network, port("en0", lan, 2))
		host := open(t, engine.Config{Network: network.Host(port("en0", lan, 1))})

		done := <-publish(t, host, engine.Set{Records: service()[1:]})
		if done.err != nil {
			t.Fatal(done.err)
		}

		time.Sleep(2400 * time.Millisecond)
		other.ask(t, query(instanceName(), wire.TypeTXT))
		time.Sleep(200 * time.Millisecond)
		other.ask(t, query(instanceName(), wire.TypeTXT))

		time.Sleep(10 * time.Second)
		synctest.Wait()

		said := other.all()

		if found := twice(said); len(found) > 0 {
			t.Errorf("said to all twice within a second: %v", found)
		}

		var text []time.Duration

		for _, message := range said {
			for _, record := range message.Answers {
				if record.Type() == wire.TypeTXT {
					text = append(text, message.at.Sub(done.at))
				}
			}
		}

		if want := []time.Duration{
			0, time.Second, 2400 * time.Millisecond, 3400 * time.Millisecond,
		}; !reflect.DeepEqual(text, want) {
			t.Errorf("the record asked for was said %v after the set was published, want %v", text, want)
		}
	})
}

// A record that is asked for between the first time it is said and the
// second is answered a second after the first, which is when it is said
// again: it is said once then, not twice.
func TestAskedForBetweenTwoSayings(t *testing.T) {
	t.Parallel()

	record := wire.Record{
		Name: instanceName(), Class: wire.ClassIN, TTL: 120, Flush: true,
		Data: wire.Text{Strings: []string{"path=/"}},
	}

	// Which of the answer and the saying comes first at that instant is
	// not said, and the one order in which the record went twice is rare:
	// one round may miss what five hundred do not.
	for range 500 {
		synctest.Test(t, func(t *testing.T) {
			var network mdnstest.Network

			other := join(t, &network, port("eth0", lan, 2), port("eth1", wifi, 12))
			host := open(t, engine.Config{Network: network.Host(port("en0", lan, 1), port("en1", wifi, 11))})

			if done := <-publish(t, host, engine.Set{Records: []wire.Record{record}}); done.err != nil {
				t.Fatal(done.err)
			}

			// Asked on the link it was said on last.
			first := other.all()
			later := first[len(first)-1].on

			time.Sleep(100 * time.Millisecond)

			for _, message := range messages(t, asks(), []wire.Question{query(instanceName(), wire.TypeTXT)}) {
				if err := other.link(t, later).Multicast(message); err != nil {
					t.Fatal(err)
				}
			}

			time.Sleep(10 * time.Second)
			synctest.Wait()

			said := slices.Concat(first, other.all())

			if found := twice(said); len(found) > 0 {
				t.Errorf("said to all twice within a second: %v", found)
			}

			times := map[string]int{}
			for _, message := range said {
				times[message.on] += len(message.Answers)
			}

			if want := map[string]int{"eth0": 3, "eth1": 3}; !reflect.DeepEqual(times, want) {
				t.Errorf("said %v times, want %v: three times on each link, the answer being one of them", times, want)
			}
		})
	}
}
