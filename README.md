# Dinamometro-Taurus

Software per la gestione del dinamometro LLoyd L5k Taurus

Applicazione Windows per le prove di trazione e lacerazione con il dinamometro Lloyd LR5K e per l’esportazione dei risultati in PDF e CSV.

## Compilazione

Su Windows 11 con Go 1.22 o successivo, esegui dalla cartella del progetto:

```powershell
go build -trimpath -ldflags "-s -w -H=windowsgui" -o LR5K-Taurus-Sages-Rapporti-v15.7.exe .
```

## Posizione carico provino

Seleziona la porta seriale della LR5K e quella del sensore USB. Dopo l’azzeramento di una prova, **Torna a posizione carico provino** usa lo zero confermato dalla LR5K e misura con il sensore USB una discesa di 5 mm rispetto a quel punto. **STOP** interrompe il movimento.

Ogni nuova consegna incrementa la revisione (v15.2, v15.3 e così via). Usa la stessa revisione nel titolo della pagina, nel titolo dell’app e nel nome dell’eseguibile. Conserva gli eseguibili delle revisioni precedenti.

Il tratto utile iniziale è la distanza rilevata dal sensore al primo carico positivo meno la correzione del sensore. Il valore predefinito è 50 mm e si può modificare in **Impostazioni**.

In **RISULTATI TEST**, **APRI REPORT** apre i PDF dalla cartella dei rapporti. **APRI DATI** parte dalla sottocartella `dati` e mostra i risultati e le curve dei CSV in sola lettura.

In trazione, **Estensimetro interno LR5K (traversa)** usa il secondo canale come spostamento in millimetri, azzerato al primo carico positivo. Se selezioni anche la porta USB del sensore, il tratto utile si calcola allo stesso istante sottraendo la correzione impostata dalla distanza letta dal sensore. Senza il sensore USB, inserisci il tratto utile iniziale per calcolare la percentuale.

Il salvataggio usa il numero di lotto come nome del PDF e del CSV. Per i controlli su particolari usa il formato `Articolo-Lotto`. Dopo conferma, il PDF esistente riceve le nuove pagine in coda e il CSV contiene i dati dell’ultimo salvataggio.
