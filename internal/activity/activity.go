// Package activity convierte los eventos públicos del libro del dojo en los Notes de la pestaña Actividad
// (ADR-014): arma el texto, corto y factual, y los publica o los retira por federation.
package activity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/duv0-x/gremio/internal/dojo"
	"github.com/duv0-x/gremio/internal/federation"
	"github.com/duv0-x/gremio/internal/medals"
)

// RetryEvery es cada cuánto Run vuelve a revisar el libro en busca de eventos sin federar.
const RetryEvery = 15 * time.Minute

// Publisher es lo que usa Actividad de federation.Server.
type Publisher interface {
	PublishEvent(ctx context.Context, e federation.Event) (int, error)
	RetractEvent(ctx context.Context, hash, rules, head string) (int, error)
	HasEventNote(ctx context.Context, hash string) (bool, error)
}

// Activity lleva los eventos del único dojo.Ledger del servidor a sus Notes: los publica al entrar al libro
// (Subscriber) y reintenta los que no se federaron (Reconcile). profileURL es https://<host>/@usuario: el respaldo
// de una medalla es su fila en la ficha (#medalla-<id>), no la prueba, que ya muestra la ficha.
type Activity struct {
	pub        Publisher
	ledger     *dojo.Ledger
	profileURL string
	// mu serializa el suscriptor y Reconcile. Junto con publish, que relee el libro, evita publicar un evento que
	// ya se retiró; si el Retire entra justo entre la lectura y la publicación, su suscriptor espera aquí y retira
	// el Note enseguida.
	mu sync.Mutex
}

func New(pub Publisher, l *dojo.Ledger, profileURL string) *Activity {
	return &Activity{pub: pub, ledger: l, profileURL: profileURL}
}

// Subscriber publica cada evento que entra al libro y retira el Note de cada evento retirado. Si falla, el evento
// ya está en el libro y Reconcile lo reintenta.
func (a *Activity) Subscriber() dojo.Subscriber {
	return func(ctx context.Context, e dojo.Event) {
		a.mu.Lock()
		defer a.mu.Unlock()
		var err error
		if e.Type == dojo.Retired {
			// La cabeza nueva es el propio evento retired: acaba de entrar al libro.
			_, err = a.pub.RetractEvent(ctx, e.Retires, dojo.Rules, e.Hash)
		} else {
			err = a.publish(ctx, e.Hash)
		}
		if err != nil {
			slog.Error("actividad: no se pudo federar el evento; se reintenta más tarde", "hash", e.Hash, "type", e.Type, "err", err)
		}
	}
}

// publish publica el Note del evento con ese hash tal como está ahora en el libro: si mientras tanto se retiró
// (es tombstone), no publica nada.
func (a *Activity) publish(ctx context.Context, hash string) error {
	events, err := a.ledger.List(ctx)
	if err != nil {
		return err
	}
	for _, e := range events {
		if e.Hash != hash {
			continue
		}
		if e.Tombstone {
			return nil
		}
		n, err := Note(events, e, a.profileURL)
		if err != nil {
			return err
		}
		_, err = a.pub.PublishEvent(ctx, n)
		return err
	}
	return fmt.Errorf("el evento %s no está en el libro", hash)
}

// Reconcile recorre el libro y federa lo que quedó pendiente: publica los eventos de Actividad que no tienen su
// Note y retira el Note de los eventos retirados que todavía lo tienen. Publicar y retirar son idempotentes por
// hash, así que se puede llamar cuantas veces haga falta. Un evento que falla no detiene a los demás.
func (a *Activity) Reconcile(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	events, err := a.ledger.List(ctx)
	if err != nil {
		return err
	}
	retiredBy := map[string]string{} // hash retirado → hash del evento retired: la cabeza de su Delete
	for _, e := range events {
		if e.Type == dojo.Retired {
			retiredBy[e.Retires] = e.Hash
		}
	}
	var errs []error
	for _, e := range events {
		if e.Type == dojo.Retired {
			continue
		}
		has, err := a.pub.HasEventNote(ctx, e.Hash)
		switch {
		case err != nil:
		case e.Tombstone && has:
			_, err = a.pub.RetractEvent(ctx, e.Hash, dojo.Rules, retiredBy[e.Hash])
		case !e.Tombstone && !has:
			err = a.publish(ctx, e.Hash) // relee el libro: el evento pudo retirarse desde que se listó
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("evento %s (%s): %w", e.Hash, e.Type, err))
		}
	}
	return errors.Join(errs...)
}

// Run reconcilia al arrancar y después cada RetryEvery, hasta que se cancela ctx.
func (a *Activity) Run(ctx context.Context) {
	tick := time.NewTicker(RetryEvery)
	defer tick.Stop()
	for {
		if err := a.Reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("actividad: quedan eventos sin federar", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Note arma el Note de un evento del libro. events es el libro (o un prefijo que incluye e): lo que sumó un reto
// se calcula con lo que había hasta ese evento, en su fecha. La cabeza que se publica es el propio evento, que es
// la cabeza del libro cuando entra.
func Note(events []dojo.Event, e dojo.Event, profileURL string) (federation.Event, error) {
	if e.Hash == "" {
		return federation.Event{}, errors.New("evento sin hash: todavía no está en el libro")
	}
	n := federation.Event{Hash: e.Hash, Type: string(e.Type), Rules: dojo.Rules, Head: e.Hash, At: e.At}
	switch e.Type {
	case dojo.ChallengeStarted:
		n.Ref, n.Text = challengeRef(e), "Empezó el reto «"+title(e)+"»"
		if e.Level.Valid() {
			n.Text += " (" + e.Level.String() + ")"
		}
		n.Text += "."
	case dojo.ChallengeCompleted:
		n.Ref = challengeRef(e)
		n.Text = fmt.Sprintf("Terminó el reto «%s» (%s, %s)", title(e), e.Level, trustLabel(e.Trust))
		if gains := gains(events, e); len(gains) > 0 {
			n.Text += ": " + strings.Join(gains, ", ") + "."
		} else {
			n.Text += ", sin sumar Entrenamiento."
		}
	case dojo.BadgeAwarded:
		// El respaldo es la medalla en la ficha, que muestra cómo se ganó y su prueba.
		n.Ref = profileURL + "#medalla-" + e.Badge.ID
		m, ok := medals.Find(e.Badge.ID)
		if !ok {
			return federation.Event{}, fmt.Errorf("la medalla %q no está en el catálogo", e.Badge.ID)
		}
		// La descripción ya termina en punto.
		n.Text = "Ganó la medalla «" + m.Name + "»: " + m.Description
	default:
		return federation.Event{}, fmt.Errorf("el evento %s no va a Actividad", e.Type)
	}
	return n, nil
}

func title(e dojo.Event) string {
	if e.Title != "" {
		return e.Title
	}
	return e.Challenge
}

// challengeRef es lo que respalda un evento de reto: la ejecución con su evidencia o, si no hay, la página del reto.
func challengeRef(e dojo.Event) string {
	if e.Execution != "" {
		return e.Execution
	}
	return e.URL
}

// trustLabel es la confianza con texto, como en la barra de la ficha (ADR-013 §7).
func trustLabel(t dojo.Trust) string {
	switch t {
	case dojo.ThirdParty:
		return "verificado por terceros"
	case dojo.Reproducible:
		return "reproducible"
	}
	return "práctica propia"
}

// gains es lo que sumó el reto en cada habilidad, como "+7 en Kubernetes": la diferencia entre los números que
// se muestran antes y después, con las reglas en la fecha del evento. Las habilidades en las que no sumó no salen.
func gains(events []dojo.Event, e dojo.Event) []string {
	for i, ev := range events {
		if ev.Hash == e.Hash {
			events = events[:i+1]
			break
		}
	}
	var out []string
	for _, s := range e.Skills {
		for _, c := range dojo.Training(events, s.Skill, e.At).Contributions {
			if c.Hash != e.Hash {
				continue
			}
			if d := int(math.Round(c.After) - math.Round(c.Before)); d > 0 {
				name := s.Skill
				if sk, ok := dojo.FindSkill(s.Skill); ok {
					name = sk.Name
				}
				out = append(out, fmt.Sprintf("+%d en %s", d, name))
			}
		}
	}
	return out
}
